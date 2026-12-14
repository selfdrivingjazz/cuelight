package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/app"
)

func TestInitGeneratesServableMaterialAndRefusesToOverwrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control")
	var stdout, stderr bytes.Buffer
	args := []string{"init", "--dir", dir, "--hostname", "cuelight.lan", "--ip", "10.0.0.5", "--public-url", "https://cuelight.lan:8443", "--database-url", "postgres://u:p@db:5432/cuelight", "--trusted-network", "10.0.0.0/8", "--trusted-network", "fd00::/8"}
	if code := run(t.Context(), args, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("init exit %d: %s", code, stderr.String())
	}
	env := readEnvFile(t, filepath.Join(dir, envFileName))
	config, err := app.LoadConfig(func(name string) (string, bool) { value, ok := env[name]; return value, ok })
	if err != nil {
		t.Fatal(err)
	}
	if len(config.TrustedNetworks) != 2 || config.TrustedNetworks[0].String() != "10.0.0.0/8" || config.TrustedNetworks[1].String() != "fd00::/8" {
		t.Fatalf("trusted networks = %v", config.TrustedNetworks)
	}
	if _, err := app.LoadStartupAssets(config); err != nil {
		t.Fatalf("generated material is not servable: %v", err)
	}

	pair, err := tls.LoadX509KeyPair(config.TLSCertificatePath, config.TLSPrivateKeyPath)
	if err != nil || len(pair.Certificate) != 2 {
		t.Fatalf("chain = %d certs, err %v; want leaf+root", len(pair.Certificate), err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	root, _ := x509.ParseCertificate(pair.Certificate[1])
	if _, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok {
		t.Fatalf("leaf key is %T, want ECDSA", leaf.PublicKey)
	}
	if _, ok := root.PublicKey.(*ecdsa.PublicKey); !ok || root.CheckSignatureFrom(root) != nil {
		t.Fatalf("root is not a self-signed ECDSA certificate")
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	for _, name := range []string{"cuelight.lan", "10.0.0.5"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots}); err != nil {
			t.Fatalf("verify %s: %v", name, err)
		}
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) > 826*24*time.Hour {
		t.Fatalf("leaf validity %s exceeds the 825-day platform limit", leaf.NotAfter.Sub(leaf.NotBefore))
	}
	for _, path := range []string{config.CAKeyPath, config.SealKeyPath, filepath.Join(dir, "tls", "server-root-key.pem"), filepath.Join(dir, envFileName)} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: mode %v err %v; want 0600", path, info.Mode().Perm(), err)
		}
	}

	before, _ := os.ReadFile(config.CAKeyPath)
	stderr.Reset()
	if code := run(t.Context(), args, nil, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "already initialized") {
		t.Fatalf("second init exit %d stderr %q; want refusal", code, stderr.String())
	}
	if code := run(t.Context(), append(args, "--exists-ok"), nil, &stdout, &stderr); code != 0 {
		t.Fatalf("--exists-ok exit %d", code)
	}
	if after, _ := os.ReadFile(config.CAKeyPath); !bytes.Equal(before, after) {
		t.Fatal("re-running init changed existing key material")
	}
}

func TestInitRefusesPartialExistingMaterial(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pki"), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"init", "--dir", dir, "--hostname", "cuelight.lan", "--exists-ok"}, nil, &stdout, &stderr); code == 0 {
		t.Fatal("init succeeded over an existing pki directory")
	}
	if _, err := os.Stat(filepath.Join(dir, envFileName)); !os.IsNotExist(err) {
		t.Fatalf("env file written despite refusal: %v", err)
	}
}

func TestInitRejectsMalformedTrustedNetwork(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control")
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"init", "--dir", dir, "--hostname", "cuelight.lan", "--trusted-network", "10.0.0.1"}, nil, &bytes.Buffer{}, &stderr); code != 2 || !strings.Contains(stderr.String(), "--trusted-network") {
		t.Fatalf("exit %d stderr %q; want usage error", code, stderr.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("init wrote %s despite refusal: %v", dir, err)
	}
}

func TestInitWritesErrorReportingExplicitlyOffByDefault(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"init", "--dir", dir, "--hostname", "cuelight.lan", "--database-url", "postgres://u:p@db:5432/cuelight"}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("init exit %d: %s", code, stderr.String())
	}
	env := readEnvFile(t, filepath.Join(dir, envFileName))
	if env["CUELIGHT_CONTROL_ERROR_REPORTING"] != "off" {
		t.Fatalf("generated env lacks an explicit off choice: %v", env)
	}
	if _, ok := env["CUELIGHT_CONTROL_ERROR_REPORTING_ENDPOINT"]; ok {
		t.Fatal("default init configured an error-reporting destination")
	}
	if !strings.Contains(stdout.String(), "Error reporting: off") {
		t.Fatalf("init output does not disclose the choice: %s", stdout.String())
	}
	config, err := app.LoadConfig(func(name string) (string, bool) { value, ok := env[name]; return value, ok })
	if err != nil || config.ErrorReporting.Enabled {
		t.Fatalf("config %+v err %v; want reporting off", config.ErrorReporting, err)
	}
}

func TestInitErrorReportingOptInRequiresEndpoint(t *testing.T) {
	for _, args := range [][]string{
		{"--error-reporting", "on"},
		{"--error-reporting-endpoint", "https://collector.lan:4318"},
		{"--error-reporting", "maybe"},
		{"--error-reporting", "on", "--error-reporting-endpoint", "https://user:pw@collector.lan:4318"},
	} {
		dir := filepath.Join(t.TempDir(), "control")
		var stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"init", "--dir", dir, "--hostname", "cuelight.lan"}, args...), nil, &bytes.Buffer{}, &stderr); code != 2 || !strings.Contains(stderr.String(), "--error-reporting") || strings.Contains(stderr.String(), "pw@") {
			t.Fatalf("%v: exit %d stderr %q; want usage error", args, code, stderr.String())
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%v: init wrote %s despite refusal", args, dir)
		}
	}
	dir := filepath.Join(t.TempDir(), "control")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"init", "--dir", dir, "--hostname", "cuelight.lan", "--database-url", "postgres://u:p@db:5432/cuelight", "--error-reporting", "on", "--error-reporting-endpoint", "https://collector.lan:4318/otlp"}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("opt-in init exit %d: %s", code, stderr.String())
	}
	env := readEnvFile(t, filepath.Join(dir, envFileName))
	config, err := app.LoadConfig(func(name string) (string, bool) { value, ok := env[name]; return value, ok })
	if err != nil || !config.ErrorReporting.Enabled || config.ErrorReporting.Target() != "https://collector.lan:4318/otlp/v1/logs" {
		t.Fatalf("config %+v err %v", config.ErrorReporting, err)
	}
	if !strings.Contains(stdout.String(), "Error reporting: on, to https://collector.lan:4318/otlp/v1/logs") {
		t.Fatalf("init output = %s", stdout.String())
	}
	// Revoking is a one-line change; the kept endpoint is then ignored.
	env["CUELIGHT_CONTROL_ERROR_REPORTING"] = "off"
	if config, err = app.LoadConfig(func(name string) (string, bool) { value, ok := env[name]; return value, ok }); err != nil || config.ErrorReporting.Enabled {
		t.Fatalf("revoked config %+v err %v", config.ErrorReporting, err)
	}
}

func TestInitReferencesExternalTLSWithoutGeneratingIt(t *testing.T) {
	source := t.TempDir()
	if code := run(t.Context(), []string{"init", "--dir", source, "--hostname", "example.ts.net"}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatal("seed init failed")
	}
	cert, key := filepath.Join(source, "tls", "server.pem"), filepath.Join(source, "tls", "server-key.pem")
	dir := filepath.Join(t.TempDir(), "control")
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"init", "--dir", dir, "--tls-cert", cert, "--tls-key", key}, nil, &bytes.Buffer{}, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	env := readEnvFile(t, filepath.Join(dir, envFileName))
	if env["CUELIGHT_CONTROL_TLS_CERT_PATH"] != cert || env["CUELIGHT_CONTROL_TLS_KEY_PATH"] != key {
		t.Fatalf("env does not reference the given TLS files: %v", env)
	}
	if _, err := os.Stat(filepath.Join(dir, "tls")); !os.IsNotExist(err) {
		t.Fatalf("TLS material generated despite --tls-cert: %v", err)
	}
}

func TestInitEnvFileSurvivesShellSourcing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state with space")
	database := "postgres://cuelight:pw@db:5432/cuelight?sslmode=disable&application_name=cuelight"
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"init", "--dir", dir, "--hostname", "studio.lan", "--network-name", "Studio Network", "--database-url", database}, nil, &bytes.Buffer{}, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	script := `set -a; . "$1"; printf '%s\n%s\n%s' "$CUELIGHT_CONTROL_NETWORK_NAME" "$CUELIGHT_CONTROL_DATABASE_URL" "$CUELIGHT_CONTROL_CAS_PATH"`
	output, err := exec.Command("/bin/sh", "-c", script, "sh", filepath.Join(dir, envFileName)).CombinedOutput()
	if err != nil {
		t.Fatalf("source env file: %v: %s", err, output)
	}
	want := "Studio Network\n" + database + "\n" + filepath.Join(dir, "cas")
	if string(output) != want {
		t.Fatalf("sourced values = %q, want %q", output, want)
	}
}

func readEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if name, value, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			values[name] = strings.Trim(value, `"`)
		}
	}
	return values
}
