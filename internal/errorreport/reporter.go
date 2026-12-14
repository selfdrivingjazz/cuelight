package errorreport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/buildinfo"
)

// RateFileName is the per-installation file that persists the hourly report
// budget across restarts, so a crash loop cannot flood the collector.
const RateFileName = "error-reporting.rate"

const (
	sendTimeout     = 3 * time.Second
	dialTimeout     = 2 * time.Second
	flushTimeout    = sendTimeout + time.Second
	maxInFlight     = 2
	maxPerHour      = 10
	maxStackFrames  = 32
	maxStackDepth   = 64
	maxSymbolBytes  = 256
	maxPayloadBytes = 16 << 10

	severityError = 17
	severityFatal = 21
)

// Component and Operation are the only free-form-looking labels a report
// carries; values outside the allowlists below are sent as "other".
type (
	Component string
	Operation string
)

const (
	ComponentControl     Component = "control"
	ComponentHTTP        Component = "http"
	ComponentPlayer      Component = "player"
	ComponentRuntime     Component = "runtime"
	ComponentStreamProxy Component = "stream-proxy"
	ComponentUpdates     Component = "updates"
	ComponentMedia       Component = "media"
	ComponentDesktop     Component = "desktop"
	ComponentCLI         Component = "cli"

	OperationServe       Operation = "serve"
	OperationRequest     Operation = "request"
	OperationRun         Operation = "run"
	OperationReconcile   Operation = "reconcile"
	OperationWatchOutput Operation = "watch-output"
	OperationWebCapture  Operation = "web-capture"
	OperationThumbnails  Operation = "thumbnails"
	OperationTest        Operation = "test"
)

var (
	knownComponents = map[Component]bool{ComponentControl: true, ComponentHTTP: true, ComponentPlayer: true, ComponentRuntime: true, ComponentStreamProxy: true, ComponentUpdates: true, ComponentMedia: true, ComponentDesktop: true, ComponentCLI: true}
	knownOperations = map[Operation]bool{OperationServe: true, OperationRequest: true, OperationRun: true, OperationReconcile: true, OperationWatchOutput: true, OperationWebCapture: true, OperationThumbnails: true, OperationTest: true}
)

const (
	kindError = "error"
	kindPanic = "panic"
	kindTest  = "test"
)

// Reporter delivers reports for one service. A nil *Reporter (reporting off)
// is valid: every method is a no-op and Recover lets panics continue untouched.
type Reporter struct {
	policy  Policy
	target  string
	service string
	client  *http.Client
	limiter *limiter
	// slots bounds in-flight deliveries; a delivery holds one slot until done.
	slots chan struct{}
	now   func() time.Time
}

// New returns nil when the policy is off. ratePath persists the hourly budget;
// empty keeps it in memory only.
func New(policy Policy, service, ratePath string) *Reporter {
	if !policy.Enabled || policy.Endpoint == nil {
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: dialTimeout}).DialContext
	return &Reporter{
		policy: policy, target: policy.Target(), service: service,
		client: &http.Client{Transport: transport, Timeout: sendTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			// Never forward credentials to a different URL.
			return http.ErrUseLastResponse
		}},
		limiter: &limiter{path: ratePath}, slots: make(chan struct{}, maxInFlight), now: time.Now,
	}
}

type record struct {
	kind       string
	severity   int
	component  Component
	operation  Operation
	errorType  string
	panicType  string
	stackTrace string
}

// Error reports an ordinary failure by category only; the error text, which
// can hold paths, URLs, or user input, is never sent. nil and cancellation are
// ignored. Sending is asynchronous; call Flush before exiting.
func (reporter *Reporter) Error(component Component, operation Operation, err error) {
	if reporter == nil || err == nil || errors.Is(err, context.Canceled) {
		return
	}
	reporter.enqueue(record{kind: kindError, severity: severityError, component: component, operation: operation, errorType: classify(err)})
}

// Recover must be deferred directly (`defer reporter.Recover(...)`). It reports
// a panic on this goroutine, waits briefly for delivery, and re-panics with the
// original value so the crash, its stack trace, and exit status are unchanged.
func (reporter *Reporter) Recover(component Component, operation Operation) {
	if reporter == nil {
		return
	}
	value := recover()
	if value == nil {
		return
	}
	reporter.panicked(component, operation, value)
	reporter.Flush()
	panic(value)
}

// Middleware reports handler panics, then re-panics so net/http still logs the
// panic and aborts the connection exactly as before. http.ErrAbortHandler is a
// deliberate abort and is not reported.
func (reporter *Reporter) Middleware(component Component, next http.Handler) http.Handler {
	if reporter == nil {
		return next
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			if value := recover(); value != nil {
				if value != http.ErrAbortHandler {
					reporter.panicked(component, OperationRequest, value)
				}
				panic(value)
			}
		}()
		next.ServeHTTP(writer, request)
	})
}

// Go runs fn on a new goroutine whose panics are reported before they crash
// the process as they would have without reporting.
func (reporter *Reporter) Go(component Component, operation Operation, fn func()) {
	go func() {
		defer reporter.Recover(component, operation)
		fn()
	}()
}

// Flush waits a bounded time for reports already being sent by taking every
// delivery slot (each in-flight delivery holds one until it finishes) and then
// releasing them. Reports enqueued while Flush holds the slots are dropped.
func (reporter *Reporter) Flush() {
	if reporter == nil {
		return
	}
	timer := time.NewTimer(flushTimeout)
	defer timer.Stop()
	acquired := 0
	defer func() {
		for range acquired {
			<-reporter.slots
		}
	}()
	for acquired < maxInFlight {
		select {
		case reporter.slots <- struct{}{}:
			acquired++
		case <-timer.C:
			return
		}
	}
}

// SendTest synchronously delivers one test record, bypassing the hourly budget,
// so an operator can confirm the endpoint and credentials.
func (reporter *Reporter) SendTest(ctx context.Context) error {
	if reporter == nil {
		return errors.New("error reporting is off")
	}
	payload, err := reporter.payload(record{kind: kindTest, severity: severityError, component: ComponentCLI, operation: OperationTest, errorType: kindTest})
	if err != nil {
		return err
	}
	return reporter.send(ctx, payload)
}

func (reporter *Reporter) panicked(component Component, operation Operation, value any) {
	reporter.enqueue(record{
		kind: kindPanic, severity: severityFatal, component: component, operation: operation, errorType: kindPanic,
		// The panic value can carry user data; only its Go type is sent.
		panicType: truncate(fmt.Sprintf("%T", value), maxSymbolBytes), stackTrace: panicStack(),
	})
}

func (reporter *Reporter) enqueue(entry record) {
	payload, err := reporter.payload(entry)
	if err != nil {
		slog.Warn("error report not sent", "reason", err)
		return
	}
	select {
	case reporter.slots <- struct{}{}:
	default:
		slog.Warn("error report not sent", "reason", "earlier reports are still being delivered")
		return
	}
	if !reporter.limiter.allow(reporter.now()) {
		<-reporter.slots
		slog.Warn("error report not sent", "reason", "hourly report limit reached", "limit", maxPerHour)
		return
	}
	go func() {
		defer func() {
			<-reporter.slots
			// A failing exporter must never replace the failure being reported.
			_ = recover()
		}()
		if err := reporter.send(context.Background(), payload); err != nil {
			slog.Warn("error report not delivered", "reason", err)
		}
	}()
}

func (reporter *Reporter) send(ctx context.Context, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, reporter.target, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header = reporter.policy.Headers.Clone()
	if request.Header == nil {
		request.Header = http.Header{}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", reporter.service)
	response, err := reporter.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("collector answered HTTP %d", response.StatusCode)
	}
	return nil
}

type otlpValue struct {
	StringValue string `json:"stringValue"`
}

type otlpAttribute struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

type otlpRecord struct {
	TimeUnixNano         string          `json:"timeUnixNano"`
	ObservedTimeUnixNano string          `json:"observedTimeUnixNano"`
	SeverityNumber       int             `json:"severityNumber"`
	SeverityText         string          `json:"severityText"`
	Body                 otlpValue       `json:"body"`
	Attributes           []otlpAttribute `json:"attributes"`
}

type otlpScope struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type otlpScopeLogs struct {
	Scope      otlpScope    `json:"scope"`
	LogRecords []otlpRecord `json:"logRecords"`
}

type otlpResource struct {
	Attributes []otlpAttribute `json:"attributes"`
}

type otlpResourceLogs struct {
	Resource  otlpResource    `json:"resource"`
	ScopeLogs []otlpScopeLogs `json:"scopeLogs"`
}

type otlpLogs struct {
	ResourceLogs []otlpResourceLogs `json:"resourceLogs"`
}

// payload encodes one OTLP/HTTP JSON log record. Everything in it comes from
// allowlists, build metadata, or Go symbol names: no messages, paths, URLs,
// addresses, hostnames, or installation/user identifiers.
func (reporter *Reporter) payload(entry record) ([]byte, error) {
	component, operation := entry.component, entry.operation
	if !knownComponents[component] {
		component = "other"
	}
	if !knownOperations[operation] {
		operation = "other"
	}
	attribute := func(key, value string) otlpAttribute { return otlpAttribute{key, otlpValue{value}} }
	attributes := []otlpAttribute{
		attribute("error.type", entry.errorType),
		attribute("app.diagnostics.kind", entry.kind),
		attribute("app.component", string(component)),
		attribute("app.operation", string(operation)),
	}
	if entry.panicType != "" {
		attributes = append(attributes, attribute("exception.type", entry.panicType))
	}
	if entry.stackTrace != "" {
		attributes = append(attributes, attribute("exception.stacktrace", entry.stackTrace))
	}
	severityText := "ERROR"
	if entry.severity == severityFatal {
		severityText = "FATAL"
	}
	now := strconv.FormatInt(reporter.now().UnixNano(), 10)
	version := truncate(buildinfo.Version, 64)
	logRecord := otlpRecord{
		TimeUnixNano:         now,
		ObservedTimeUnixNano: now,
		SeverityNumber:       entry.severity,
		SeverityText:         severityText,
		Body:                 otlpValue{fmt.Sprintf("%s %s in %s/%s", reporter.service, entry.kind, component, operation)},
		Attributes:           attributes,
	}
	resource := otlpResource{Attributes: []otlpAttribute{
		attribute("service.name", reporter.service),
		attribute("service.version", version),
		attribute("os.type", runtime.GOOS),
		attribute("host.arch", hostArch()),
	}}
	scope := otlpScope{Name: "github.com/selfdrivingjazz/cuelight/internal/errorreport", Version: version}
	logs := otlpLogs{ResourceLogs: []otlpResourceLogs{{Resource: resource, ScopeLogs: []otlpScopeLogs{{Scope: scope, LogRecords: []otlpRecord{logRecord}}}}}}
	encoded, err := json.Marshal(logs)
	if err != nil {
		return nil, err
	}
	if len(encoded) > maxPayloadBytes {
		return nil, fmt.Errorf("report exceeds %d bytes", maxPayloadBytes)
	}
	return encoded, nil
}

// hostArch maps GOARCH to OpenTelemetry host.arch values.
func hostArch() string {
	switch runtime.GOARCH {
	case "arm":
		return "arm32"
	case "386":
		return "x86"
	default:
		return runtime.GOARCH
	}
}

// classify maps an error chain to a bounded category.
func classify(err error) string {
	var (
		sqlState      interface{ SQLState() string }
		verification  *tls.CertificateVerificationError
		unknownIssuer x509.UnknownAuthorityError
		hostname      x509.HostnameError
		invalid       x509.CertificateInvalidError
		recordHeader  tls.RecordHeaderError
		alert         tls.AlertError
		netErr        net.Error
		opErr         *net.OpError
		dnsErr        *net.DNSError
		pathErr       *fs.PathError
		syscallErr    *os.SyscallError
		syntaxErr     *json.SyntaxError
		typeErr       *json.UnmarshalTypeError
	)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &sqlState):
		return "database"
	case errors.As(err, &verification), errors.As(err, &unknownIssuer), errors.As(err, &hostname), errors.As(err, &invalid), errors.As(err, &recordHeader), errors.As(err, &alert):
		return "tls"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.As(err, &opErr), errors.As(err, &dnsErr):
		return "network"
	case errors.Is(err, fs.ErrNotExist):
		return "io.not_found"
	case errors.Is(err, fs.ErrPermission):
		return "io.permission"
	case errors.As(err, &pathErr), errors.As(err, &syscallErr):
		return "io"
	case errors.As(err, &syntaxErr), errors.As(err, &typeErr):
		return "json"
	default:
		return "other"
	}
}

// panicStack lists function:line for the panicking frames. It runs inside a
// deferred call, so the frames below runtime.gopanic are where the panic
// happened. File paths, arguments, and goroutine state are omitted.
func panicStack() string {
	pcs := make([]uintptr, maxStackDepth)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	var all []runtime.Frame
	for {
		frame, more := frames.Next()
		all = append(all, frame)
		if !more {
			break
		}
	}
	for index, frame := range all {
		if frame.Function == "runtime.gopanic" {
			all = all[index+1:]
			break
		}
	}
	lines := make([]string, 0, min(len(all), maxStackFrames))
	for _, frame := range all {
		if len(lines) == maxStackFrames {
			break
		}
		function := frame.Function
		if function == "" {
			function = "?"
		}
		lines = append(lines, truncate(function, maxSymbolBytes)+":"+strconv.Itoa(frame.Line))
	}
	return strings.Join(lines, "\n")
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

// limiter allows maxPerHour reports per rolling hour, persisted to path when
// set. The in-memory record is never discarded in favour of the file: when the
// file is readable but cannot be updated, the longer of the two windows wins,
// so persistence failures can only make the limiter stricter.
type limiter struct {
	mutex sync.Mutex
	path  string
	sent  []time.Time
}

func (limiter *limiter) allow(now time.Time) bool {
	limiter.mutex.Lock()
	defer limiter.mutex.Unlock()
	cutoff := now.Add(-time.Hour)
	recent := withinWindow(limiter.sent, cutoff)
	if limiter.path != "" {
		if stored, err := readRateFile(limiter.path); err == nil {
			if storedRecent := withinWindow(stored, cutoff); len(storedRecent) > len(recent) {
				recent = storedRecent
			}
		}
	}
	if len(recent) >= maxPerHour {
		limiter.sent = recent
		return false
	}
	limiter.sent = append(recent, now)
	if limiter.path != "" {
		if err := writeRateFile(limiter.path, limiter.sent); err != nil {
			slog.Warn("error report budget not persisted", "reason", err)
		}
	}
	return true
}

// withinWindow returns a new slice of the times after cutoff.
func withinWindow(times []time.Time, cutoff time.Time) []time.Time {
	recent := make([]time.Time, 0, len(times)+1)
	for _, at := range times {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	return recent
}

func readRateFile(path string) ([]time.Time, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var sent []time.Time
	scanner := bufio.NewScanner(io.LimitReader(file, 4<<10))
	for scanner.Scan() && len(sent) < 2*maxPerHour {
		if seconds, err := strconv.ParseInt(strings.TrimSpace(scanner.Text()), 10, 64); err == nil {
			sent = append(sent, time.Unix(seconds, 0))
		}
	}
	return sent, scanner.Err()
}

func writeRateFile(path string, sent []time.Time) error {
	var content strings.Builder
	for _, at := range sent {
		content.WriteString(strconv.FormatInt(at.Unix(), 10))
		content.WriteByte('\n')
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".error-reporting-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.WriteString(content.String()); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}
