package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/buildinfo"
)

func TestRunReportsActionableConfigurationError(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run(context.Background(), nil, func(string) (string, bool) {
		return "", false
	}, &stdout, &stderr)
	if exitCode != 2 {
		t.Fatalf("exit code = %d, want 2", exitCode)
	}
	if !strings.Contains(stderr.String(), "CUELIGHT_CONTROL_DATABASE_URL") || !strings.Contains(stderr.String(), "is required") {
		t.Fatalf("stderr is not actionable: %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
}

func TestRunServeModeHasExplicitDispatch(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"serve"}, func(string) (string, bool) { return "", false }, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want configuration exit 2; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "CUELIGHT_CONTROL_DATABASE_URL") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestRunAdminTokenModeValidatesDatabaseWithoutTLSAssets(t *testing.T) {
	var stdout, stderr bytes.Buffer
	lookup := func(name string) (string, bool) {
		if name == "CUELIGHT_CONTROL_DATABASE_URL" {
			return "", false
		}
		switch name {
		case "CUELIGHT_CONTROL_TLS_CERT_PATH", "CUELIGHT_CONTROL_TLS_KEY_PATH", "CUELIGHT_CONTROL_PUBLISHER_KEY_PATH", "CUELIGHT_CONTROL_CAS_PATH":
			return "unused-" + name, true
		}
		return "", false
	}
	if code := run(context.Background(), []string{"admin", "token", "create"}, lookup, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "CUELIGHT_CONTROL_DATABASE_URL") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("unexpected secret output: %q", stdout.String())
	}
}

func TestRunRejectsAmbiguousMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"admin", "token"}, nil, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "usage") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestRunVersionDoesNotRequireRuntimeConfiguration(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run(context.Background(), []string{"-version"}, nil, &stdout, &stderr)
	if exitCode != 0 || stdout.String() != buildinfo.String("cuelight-control")+"\n" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", exitCode, stdout.String(), stderr.String())
	}
}

// A real startup failure with reporting on reaches the configured OTLP
// collector with only bounded fields, and the exit status is unchanged.
func TestServeFailureIsReportedOnlyWhenOptedIn(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	dir := filepath.Join(t.TempDir(), "private-studio")
	databaseURL := "postgres://cuelight:db-secret-pw@" + closed.Addr().String() + "/cuelight?sslmode=disable"
	if code := run(t.Context(), []string{"init", "--dir", dir, "--hostname", "cuelight.lan", "--listen", "127.0.0.1:0", "--database-url", databaseURL}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("init exit %d", code)
	}
	env := readEnvFile(t, filepath.Join(dir, envFileName))
	env["CUELIGHT_CONTROL_DATABASE_TIMEOUT"] = "1s"
	lookup := func(name string) (string, bool) { value, ok := env[name]; return value, ok }

	bodies := make(chan []byte, 4)
	collector := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		bodies <- body
	}))
	t.Cleanup(collector.Close)

	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"serve"}, lookup, &bytes.Buffer{}, &stderr); code != 1 {
		t.Fatalf("serve exit %d, want 1: %s", code, stderr.String())
	}
	if len(bodies) != 0 {
		t.Fatal("default (off) installation sent a report")
	}

	env["CUELIGHT_CONTROL_ERROR_REPORTING"] = "on"
	env["CUELIGHT_CONTROL_ERROR_REPORTING_ENDPOINT"] = collector.URL
	stderr.Reset()
	if code := run(t.Context(), []string{"serve"}, lookup, &bytes.Buffer{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "ping PostgreSQL") {
		t.Fatalf("serve exit %d, want the same failure: %s", code, stderr.String())
	}
	var body []byte
	select {
	case body = <-bodies:
	default:
		t.Fatal("serve failure was not reported before exit")
	}
	for _, leaked := range []string{"db-secret-pw", "private-studio", "PostgreSQL", "cuelight.lan", "sslmode"} {
		if bytes.Contains(body, []byte(leaked)) {
			t.Fatalf("report leaks %q: %s", leaked, body)
		}
	}
	var decoded struct {
		ResourceLogs []struct {
			ScopeLogs []struct {
				LogRecords []struct {
					Attributes []struct {
						Key   string `json:"key"`
						Value struct {
							StringValue string `json:"stringValue"`
						} `json:"value"`
					} `json:"attributes"`
				} `json:"logRecords"`
			} `json:"scopeLogs"`
		} `json:"resourceLogs"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil || len(decoded.ResourceLogs) != 1 {
		t.Fatalf("report is not OTLP JSON: %v %s", err, body)
	}
	attributes := map[string]string{}
	for _, attribute := range decoded.ResourceLogs[0].ScopeLogs[0].LogRecords[0].Attributes {
		attributes[attribute.Key] = attribute.Value.StringValue
	}
	if attributes["error.type"] != "network" || attributes["app.component"] != "control" || attributes["app.operation"] != "serve" || attributes["app.diagnostics.kind"] != "error" {
		t.Fatalf("attributes = %v", attributes)
	}
}
