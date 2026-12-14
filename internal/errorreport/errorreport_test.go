package errorreport

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func lookupFrom(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func TestPolicyIsOffByDefaultAndWhileOffIgnoresDestination(t *testing.T) {
	for _, values := range []map[string]string{
		{},
		{"P_ERROR_REPORTING": ""},
		{"P_ERROR_REPORTING": "off", "P_ERROR_REPORTING_ENDPOINT": "not a url", "P_ERROR_REPORTING_HEADERS": "broken"},
		{"P_ERROR_REPORTING": "0", "P_ERROR_REPORTING_ENDPOINT": "https://collector.example:4318"},
	} {
		policy, err := LoadPolicy(lookupFrom(values), "P_")
		if err != nil || policy.Enabled {
			t.Fatalf("%v: policy %+v err %v; want off", values, policy, err)
		}
		if New(policy, "svc", "") != nil {
			t.Fatalf("%v: off policy produced a reporter", values)
		}
		if !strings.HasPrefix(policy.Describe(), "off") {
			t.Fatalf("describe = %q", policy.Describe())
		}
	}
}

func TestDoNotTrackOverridesEnabledPolicy(t *testing.T) {
	for _, value := range []string{"1", "true", " TRUE "} {
		policy, err := LoadPolicy(lookupFrom(map[string]string{"DO_NOT_TRACK": value, "P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": "https://collector.example:4318"}), "P_")
		if err != nil || policy.Enabled || !policy.DoNotTrack || New(policy, "svc", "") != nil || !strings.Contains(policy.Describe(), "DO_NOT_TRACK") {
			t.Fatalf("DO_NOT_TRACK=%q: policy %+v err %v", value, policy, err)
		}
	}
	if _, err := LoadPolicy(lookupFrom(map[string]string{"DO_NOT_TRACK": "1", "P_ERROR_REPORTING": "on"}), "P_"); err != nil {
		t.Fatalf("DO_NOT_TRACK must win even over an incomplete opt-in: %v", err)
	}
	policy, err := LoadPolicy(lookupFrom(map[string]string{"DO_NOT_TRACK": "0", "P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": "https://collector.example:4318"}), "P_")
	if err != nil || !policy.Enabled {
		t.Fatalf("DO_NOT_TRACK=0 should leave the explicit opt-in: %+v %v", policy, err)
	}
	server, deliveries := collector(t, http.StatusOK)
	var stdout, stderr bytes.Buffer
	if code := Command(t.Context(), []string{"test"}, lookupFrom(map[string]string{"DO_NOT_TRACK": "1", "P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": server.URL}), "P_", "svc", &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "DO_NOT_TRACK") {
		t.Fatalf("test under DO_NOT_TRACK: %d %q", code, stderr.String())
	}
	expectNothing(t, deliveries)
}

func TestEnablingRequiresUsableEndpoint(t *testing.T) {
	_, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "on"}), "P_")
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "P_ERROR_REPORTING_ENDPOINT" || !strings.Contains(err.Error(), "no default collector") {
		t.Fatalf("on without endpoint: %v; want a clear endpoint error", err)
	}
	if _, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "maybe"}), "P_"); err == nil {
		t.Fatal("accepted an ambiguous switch value")
	}
	for _, endpoint := range []string{"collector:4318", "ftp://collector", "https://user:pw@collector", "https://collector/?token=x", "https://collector/?", "https://collector/#x", "https://"} {
		if _, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": endpoint}), "P_"); err == nil {
			t.Fatalf("accepted endpoint %q", endpoint)
		}
		if _, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": endpoint}), "P_"); err != nil && strings.Contains(err.Error(), "pw") {
			t.Fatalf("endpoint error leaks credentials: %v", err)
		}
	}
	credentials := "Authorization=Basic%20c2VjcmV0"
	if _, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": "http://collector.lan:4318", "P_ERROR_REPORTING_HEADERS": credentials}), "P_"); err == nil {
		t.Fatal("accepted credentials over plain http to a remote collector")
	}
	for _, endpoint := range []string{"http://127.0.0.1:4318", "http://localhost:4318", "https://collector.lan:4318"} {
		policy, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": endpoint, "P_ERROR_REPORTING_HEADERS": credentials}), "P_")
		if err != nil || !policy.Enabled || policy.Headers.Get("Authorization") != "Basic c2VjcmV0" {
			t.Fatalf("%s: policy %+v err %v", endpoint, policy, err)
		}
	}
	for _, headers := range []string{"novalue", "Bad Name=x", "Host=evil", "X-Key=%zz"} {
		_, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": "https://c", "P_ERROR_REPORTING_HEADERS": headers}), "P_")
		if err == nil {
			t.Fatalf("accepted headers %q", headers)
		}
		if strings.Contains(err.Error(), "evil") || strings.Contains(err.Error(), "%zz") {
			t.Fatalf("header error echoes a value: %v", err)
		}
	}
}

func TestDescribeAndTargetNeverShowCredentials(t *testing.T) {
	policy, err := LoadPolicy(lookupFrom(map[string]string{
		"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": "https://otlp.example/otlp/",
		"P_ERROR_REPORTING_HEADERS": "Authorization=Basic%20c2VjcmV0,X-Scope-OrgID=tenant-secret",
	}), "P_")
	if err != nil {
		t.Fatal(err)
	}
	if policy.Target() != "https://otlp.example/otlp/v1/logs" {
		t.Fatalf("target = %q", policy.Target())
	}
	description := policy.Describe()
	if !strings.Contains(description, "Authorization=<redacted>") || strings.Contains(description, "c2VjcmV0") || strings.Contains(description, "tenant-secret") || strings.Contains(description, "Basic") {
		t.Fatalf("describe = %q", description)
	}
}

type marker struct{}

func (marker) ServeHTTP(http.ResponseWriter, *http.Request) {}

func TestOffReporterIsInertAndLeavesPanicsAlone(t *testing.T) {
	var reporter *Reporter
	reporter.Error(ComponentPlayer, OperationRun, errors.New("x"))
	reporter.Flush()
	if _, ok := reporter.Middleware(ComponentHTTP, marker{}).(marker); !ok {
		t.Fatal("off reporter wrapped the handler")
	}
	if err := reporter.SendTest(t.Context()); err == nil {
		t.Fatal("off reporter claimed a test report was sent")
	}
	recovered := func() (value any) {
		defer func() { value = recover() }()
		defer reporter.Recover(ComponentPlayer, OperationRun)
		panic("boom")
	}()
	if recovered != "boom" {
		t.Fatalf("panic value = %v", recovered)
	}
}

type delivery struct {
	path    string
	headers http.Header
	body    []byte
}

func collector(t *testing.T, status int) (*httptest.Server, chan delivery) {
	t.Helper()
	deliveries := make(chan delivery, 32)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		deliveries <- delivery{request.URL.Path, request.Header.Clone(), body}
		writer.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server, deliveries
}

func enabledReporter(t *testing.T, endpoint, ratePath string) *Reporter {
	t.Helper()
	policy, err := LoadPolicy(lookupFrom(map[string]string{"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": endpoint, "P_ERROR_REPORTING_HEADERS": "Authorization=Bearer%20collector-token"}), "P_")
	if err != nil {
		t.Fatal(err)
	}
	reporter := New(policy, "cuelight-test", ratePath)
	if reporter == nil {
		t.Fatal("enabled policy produced no reporter")
	}
	return reporter
}

func receive(t *testing.T, deliveries chan delivery) delivery {
	t.Helper()
	select {
	case got := <-deliveries:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("collector received nothing")
		return delivery{}
	}
}

func expectNothing(t *testing.T, deliveries chan delivery) {
	t.Helper()
	select {
	case got := <-deliveries:
		t.Fatalf("unexpected report: %s", got.body)
	case <-time.After(100 * time.Millisecond):
	}
}

func decode(t *testing.T, body []byte) (resource, record map[string]string, logRecord otlpRecord) {
	t.Helper()
	var logs otlpLogs
	if err := json.Unmarshal(body, &logs); err != nil || len(logs.ResourceLogs) != 1 || len(logs.ResourceLogs[0].ScopeLogs) != 1 || len(logs.ResourceLogs[0].ScopeLogs[0].LogRecords) != 1 {
		t.Fatalf("not a single OTLP log record (%v): %s", err, body)
	}
	flatten := func(attributes []otlpAttribute) map[string]string {
		values := map[string]string{}
		for _, attribute := range attributes {
			values[attribute.Key] = attribute.Value.StringValue
		}
		return values
	}
	logRecord = logs.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	return flatten(logs.ResourceLogs[0].Resource.Attributes), flatten(logRecord.Attributes), logRecord
}

func TestErrorReportCarriesOnlyAllowlistedFields(t *testing.T) {
	server, deliveries := collector(t, http.StatusOK)
	reporter := enabledReporter(t, server.URL+"/otlp", filepath.Join(t.TempDir(), RateFileName))
	failure := fmt.Errorf("open /home/alice/secret-show.mp4 for https://cdn.example/x?token=abc from 10.1.2.3: %w", &fs.PathError{Op: "open", Path: "/home/alice/secret-show.mp4", Err: fs.ErrNotExist})
	reporter.Error(ComponentPlayer, OperationRun, failure)
	reporter.Flush()
	got := receive(t, deliveries)
	if got.path != "/otlp/v1/logs" || got.headers.Get("Authorization") != "Bearer collector-token" || got.headers.Get("Content-Type") != "application/json" {
		t.Fatalf("request path %q headers %v", got.path, got.headers)
	}
	for _, leaked := range []string{"alice", "secret-show", "cdn.example", "token=abc", "10.1.2.3", "collector-token"} {
		if bytes.Contains(got.body, []byte(leaked)) {
			t.Fatalf("report leaks %q: %s", leaked, got.body)
		}
	}
	resource, record, logRecord := decode(t, got.body)
	if resource["service.name"] != "cuelight-test" || resource["os.type"] == "" || resource["host.arch"] == "" || resource["service.version"] == "" {
		t.Fatalf("resource = %v", resource)
	}
	for _, identifying := range []string{"host.name", "service.instance.id", "host.id", "user.id"} {
		if _, ok := resource[identifying]; ok {
			t.Fatalf("resource carries identifier %s", identifying)
		}
	}
	want := map[string]string{"error.type": "io.not_found", "app.diagnostics.kind": "error", "app.component": "player", "app.operation": "run"}
	if fmt.Sprint(record) != fmt.Sprint(want) {
		t.Fatalf("attributes = %v, want %v", record, want)
	}
	if logRecord.SeverityNumber != severityError || logRecord.Body.StringValue != "cuelight-test error in player/run" {
		t.Fatalf("record = %+v", logRecord)
	}
}

func TestUnknownLabelsAreSentAsOther(t *testing.T) {
	server, deliveries := collector(t, http.StatusOK)
	reporter := enabledReporter(t, server.URL, "")
	reporter.Error(Component("alice@example.com"), Operation("/srv/media/private"), errors.New("x"))
	reporter.Flush()
	got := receive(t, deliveries)
	_, record, _ := decode(t, got.body)
	if record["app.component"] != "other" || record["app.operation"] != "other" || bytes.Contains(got.body, []byte("alice")) || bytes.Contains(got.body, []byte("private")) {
		t.Fatalf("labels leaked: %s", got.body)
	}
}

func TestCancellationIsNotReported(t *testing.T) {
	server, deliveries := collector(t, http.StatusOK)
	reporter := enabledReporter(t, server.URL, "")
	reporter.Error(ComponentPlayer, OperationRun, fmt.Errorf("shutting down: %w", context.Canceled))
	reporter.Error(ComponentPlayer, OperationRun, nil)
	reporter.Flush()
	expectNothing(t, deliveries)
}

type secretPanic struct{ detail string }

func panickingReconcile(reporter *Reporter) (value any) {
	defer func() { value = recover() }()
	defer reporter.Recover(ComponentRuntime, OperationReconcile)
	panic(secretPanic{"user-secret-detail"})
}

func TestRecoverReportsPanicAndRepanicsOriginalValue(t *testing.T) {
	server, deliveries := collector(t, http.StatusOK)
	reporter := enabledReporter(t, server.URL, "")
	if value := panickingReconcile(reporter); value != (secretPanic{"user-secret-detail"}) {
		t.Fatalf("re-panicked with %v", value)
	}
	got := receive(t, deliveries)
	if bytes.Contains(got.body, []byte("user-secret-detail")) || bytes.Contains(got.body, []byte(".go:")) {
		t.Fatalf("panic report leaks value or file paths: %s", got.body)
	}
	_, record, logRecord := decode(t, got.body)
	if logRecord.SeverityNumber != severityFatal || record["app.diagnostics.kind"] != "panic" || record["error.type"] != "panic" || record["exception.type"] != "errorreport.secretPanic" {
		t.Fatalf("panic record = %v (%+v)", record, logRecord)
	}
	stack := record["exception.stacktrace"]
	if !strings.HasPrefix(stack, "github.com/selfdrivingjazz/cuelight/internal/errorreport.panickingReconcile:") || strings.Contains(stack, "runtime.gopanic") || strings.Count(stack, "\n") >= maxStackFrames {
		t.Fatalf("stack = %q", stack)
	}
}

func TestMiddlewareReportsHandlerPanicsWithoutChangingServerBehavior(t *testing.T) {
	collectorServer, deliveries := collector(t, http.StatusOK)
	reporter := enabledReporter(t, collectorServer.URL, "")
	handler := reporter.Middleware(ComponentHTTP, http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/abort" {
			panic(http.ErrAbortHandler)
		}
		panic("secret request detail")
	}))
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Start()
	t.Cleanup(server.Close)
	if response, err := http.Get(server.URL + "/boom?q=private"); err == nil {
		response.Body.Close()
		t.Fatal("handler panic no longer aborts the connection")
	}
	got := receive(t, deliveries)
	_, record, _ := decode(t, got.body)
	if record["app.component"] != "http" || record["app.operation"] != "request" || bytes.Contains(got.body, []byte("secret")) || bytes.Contains(got.body, []byte("private")) {
		t.Fatalf("handler panic report = %s", got.body)
	}
	if response, err := http.Get(server.URL + "/abort"); err == nil {
		response.Body.Close()
	}
	expectNothing(t, deliveries)
}

func TestExporterFailuresAreBoundedAndNeverRedirected(t *testing.T) {
	failing, failures := collector(t, http.StatusInternalServerError)
	reporter := enabledReporter(t, failing.URL, "")
	if err := reporter.SendTest(t.Context()); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("send to failing collector = %v", err)
	}
	<-failures

	elsewhere, stolen := collector(t, http.StatusOK)
	redirecting := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, elsewhere.URL+"/v1/logs", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)
	if err := enabledReporter(t, redirecting.URL, "").SendTest(t.Context()); err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("redirect = %v", err)
	}
	expectNothing(t, stolen)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedURL := "http://" + listener.Addr().String()
	listener.Close()
	unreachable := enabledReporter(t, closedURL, "")
	started := time.Now()
	unreachable.Error(ComponentControl, OperationServe, errors.New("x"))
	unreachable.Flush()
	if elapsed := time.Since(started); elapsed > flushTimeout+time.Second {
		t.Fatalf("unreachable collector held the caller for %s", elapsed)
	}
}

func TestHourlyBudgetPersistsAcrossRestarts(t *testing.T) {
	var delivered atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { delivered.Add(1) }))
	t.Cleanup(server.Close)
	ratePath := filepath.Join(t.TempDir(), RateFileName)
	now := time.Unix(1_800_000_000, 0)
	reporter := enabledReporter(t, server.URL, ratePath)
	reporter.now = func() time.Time { return now }
	for range maxPerHour + 3 {
		reporter.Error(ComponentControl, OperationServe, errors.New("x"))
		reporter.Flush()
	}
	if delivered.Load() != maxPerHour {
		t.Fatalf("delivered %d reports in an hour, want %d", delivered.Load(), maxPerHour)
	}
	restarted := enabledReporter(t, server.URL, ratePath)
	restarted.now = func() time.Time { return now.Add(30 * time.Minute) }
	restarted.Error(ComponentControl, OperationServe, errors.New("x"))
	restarted.Flush()
	if delivered.Load() != maxPerHour {
		t.Fatal("a restart reset the hourly budget")
	}
	restarted.now = func() time.Time { return now.Add(61 * time.Minute) }
	restarted.Error(ComponentControl, OperationServe, errors.New("x"))
	restarted.Flush()
	if delivered.Load() != maxPerHour+1 {
		t.Fatal("budget did not recover after an hour")
	}
}

// A rate file that stays readable while updates fail must not reset the budget.
func TestHourlyBudgetHoldsWhenRateFileIsReadableButNotWritable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	ratePath := filepath.Join(dir, RateFileName)
	seeded := strconv.FormatInt(now.Add(-10*time.Minute).Unix(), 10) + "\n" + strconv.FormatInt(now.Add(-5*time.Minute).Unix(), 10) + "\n"
	if err := os.WriteFile(ratePath, []byte(seeded), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if probe, err := os.CreateTemp(dir, "probe-*"); err == nil {
		probe.Close()
		t.Skip("directory permissions are not enforced for this user")
	}
	budget := &limiter{path: ratePath}
	allowed := 0
	for index := range 3 * maxPerHour {
		if budget.allow(now.Add(time.Duration(index) * time.Second)) {
			allowed++
		}
	}
	if allowed != maxPerHour-2 {
		t.Fatalf("allowed %d reports with an unwritable rate file, want %d (cap minus the 2 already recorded)", allowed, maxPerHour-2)
	}
	if stored, err := readRateFile(ratePath); err != nil || len(stored) != 2 {
		t.Fatalf("rate file changed despite a read-only directory: %v %v", stored, err)
	}
}

// Reports and flushes from many goroutines must neither race nor panic, and a
// Flush that starts after a report waits for its delivery.
func TestConcurrentReportsAndFlushes(t *testing.T) {
	var delivered atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(20 * time.Millisecond)
		delivered.Add(1)
	}))
	t.Cleanup(server.Close)
	reporter := enabledReporter(t, server.URL, "")
	var group sync.WaitGroup
	for range 64 {
		group.Add(2)
		go func() {
			defer group.Done()
			reporter.Error(ComponentControl, OperationServe, errors.New("x"))
		}()
		go func() {
			defer group.Done()
			reporter.Flush()
		}()
	}
	group.Wait()
	reporter.Flush()
	if got := delivered.Load(); got > maxPerHour {
		t.Fatalf("delivered %d reports, cap is %d", got, maxPerHour)
	}
	if len(reporter.slots) != 0 {
		t.Fatalf("%d delivery slots still held after Flush", len(reporter.slots))
	}

	fresh := enabledReporter(t, server.URL, "")
	before := delivered.Load()
	fresh.Error(ComponentControl, OperationServe, errors.New("x"))
	fresh.Flush()
	if delivered.Load() != before+1 {
		t.Fatal("Flush returned before the in-flight report was delivered")
	}
}

type sqlStateError struct{}

func (sqlStateError) Error() string    { return "relation \"customers\" does not exist" }
func (sqlStateError) SQLState() string { return "42P01" }

func TestClassifyIsBounded(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("probe: %w", context.DeadlineExceeded), "timeout"},
		{fmt.Errorf("query: %w", sqlStateError{}), "database"},
		{fmt.Errorf("verify: %w", x509.UnknownAuthorityError{}), "tls"},
		{&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")}, "network"},
		{fmt.Errorf("read: %w", fs.ErrPermission), "io.permission"},
		{fmt.Errorf("decode: %w", &json.SyntaxError{}), "json"},
		{errors.New("/home/alice/file"), "other"},
	} {
		if got := classify(test.err); got != test.want {
			t.Fatalf("classify(%v) = %q, want %q", test.err, got, test.want)
		}
	}
}

func TestCommandStatusAndTest(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Command(t.Context(), []string{"status"}, lookupFrom(nil), "P_", "svc", &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "off") {
		t.Fatalf("status off: %d %q %q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	if code := Command(t.Context(), []string{"test"}, lookupFrom(nil), "P_", "svc", &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "nothing is sent") {
		t.Fatalf("test while off: %d %q", code, stderr.String())
	}
	stderr.Reset()
	if code := Command(t.Context(), []string{"status"}, lookupFrom(map[string]string{"P_ERROR_REPORTING": "on"}), "P_", "svc", &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "P_ERROR_REPORTING_ENDPOINT") {
		t.Fatalf("status on without endpoint: %d %q", code, stderr.String())
	}
	server, deliveries := collector(t, http.StatusOK)
	enabled := lookupFrom(map[string]string{"P_ERROR_REPORTING": "on", "P_ERROR_REPORTING_ENDPOINT": server.URL, "P_ERROR_REPORTING_HEADERS": "Authorization=Bearer%20collector-token"})
	stdout.Reset()
	if code := Command(t.Context(), []string{"status"}, enabled, "P_", "svc", &stdout, &stderr); code != 0 || strings.Contains(stdout.String(), "collector-token") || !strings.Contains(stdout.String(), "<redacted>") {
		t.Fatalf("status on: %d %q", code, stdout.String())
	}
	expectNothing(t, deliveries)
	stdout.Reset()
	if code := Command(t.Context(), []string{"test"}, enabled, "P_", "svc", &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "delivered") {
		t.Fatalf("test on: %d %q %q", code, stdout.String(), stderr.String())
	}
	_, record, _ := decode(t, receive(t, deliveries).body)
	if record["app.diagnostics.kind"] != "test" {
		t.Fatalf("test record = %v", record)
	}
}
