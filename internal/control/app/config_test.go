package app

import (
	"errors"
	"strings"
	"testing"
)

func TestLoadConfigRequiresEveryDurableAndSecretPath(t *testing.T) {
	values := validConfigEnvironment()
	for _, required := range []string{
		"CUELIGHT_CONTROL_DATABASE_URL",
		"CUELIGHT_CONTROL_TLS_CERT_PATH",
		"CUELIGHT_CONTROL_TLS_KEY_PATH",
		"CUELIGHT_CONTROL_PUBLISHER_KEY_PATH",
		"CUELIGHT_CONTROL_CAS_PATH",
	} {
		t.Run(required, func(t *testing.T) {
			copy := cloneEnvironment(values)
			delete(copy, required)
			_, err := LoadConfig(mapLookup(copy))
			var configErr *ConfigError
			if !errors.As(err, &configErr) || configErr.Field != required {
				t.Fatalf("error = %v, want ConfigError for %s", err, required)
			}
		})
	}
}

func TestLoadConfigRejectsOutOfBoundsValues(t *testing.T) {
	tests := []struct {
		name  string
		field string
		value string
	}{
		{"zero database connections", "CUELIGHT_CONTROL_DATABASE_MAX_CONNECTIONS", "0"},
		{"too many database connections", "CUELIGHT_CONTROL_DATABASE_MAX_CONNECTIONS", "65"},
		{"idle exceeds open", "CUELIGHT_CONTROL_DATABASE_MAX_IDLE", "17"},
		{"unbounded database wait", "CUELIGHT_CONTROL_DATABASE_TIMEOUT", "31s"},
		{"short shutdown", "CUELIGHT_CONTROL_SHUTDOWN_TIMEOUT", "500ms"},
		{"large headers", "CUELIGHT_CONTROL_MAX_HEADER_BYTES", "1048577"},
		{"insecure public URL", "CUELIGHT_CONTROL_PUBLIC_URL", "http://controller.example"},
		{"insecure remote", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "http://phone.example"},
		{"relative remote", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "/remote/"},
		{"missing remote host", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "https://:443"},
		{"remote credentials", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "https://user@phone.example"},
		{"remote path", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "https://phone.example/app"},
		{"remote query", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "https://phone.example/?"},
		{"remote fragment", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "https://phone.example/#token"},
		{"remote port", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "https://phone.example:65536"},
		{"malformed remote", "CUELIGHT_CONTROL_REMOTE_PUBLIC_URL", "https://[phone.example]"},
		{"bare trusted address", "CUELIGHT_CONTROL_TRUSTED_NETWORKS", "10.0.0.0/8,192.168.1.10"},
		{"malformed trusted prefix", "CUELIGHT_CONTROL_TRUSTED_NETWORKS", "10.0.0.0/33"},
		{"relative local media root", "CUELIGHT_CONTROL_MEDIA_ROOTS", "relative/directory"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			values := validConfigEnvironment()
			values[test.field] = test.value
			_, err := LoadConfig(mapLookup(values))
			var configErr *ConfigError
			if !errors.As(err, &configErr) || configErr.Field != test.field {
				t.Fatalf("error = %v, want ConfigError for %s", err, test.field)
			}
		})
	}
}

func TestLoadConfigRemoteOriginDoesNotReplacePublicURL(t *testing.T) {
	values := validConfigEnvironment()
	for _, origin := range []string{"", "https://phone.example:8486/", "https://[2001:db8::1]"} {
		values["CUELIGHT_CONTROL_REMOTE_PUBLIC_URL"] = origin
		config, err := LoadConfig(mapLookup(values))
		if err != nil || config.RemotePublicURL != origin || config.PublicURL != "https://controller.example" {
			t.Fatalf("remote = %q, public = %q, err = %v", config.RemotePublicURL, config.PublicURL, err)
		}
	}
}

func TestHTTPOptInOnlyAppliesToRemoteOrigin(t *testing.T) {
	values := validConfigEnvironment()
	values["CUELIGHT_CONTROL_REMOTE_ALLOW_HTTP"] = "on"
	values["CUELIGHT_CONTROL_REMOTE_PUBLIC_URL"] = "http://phone.example:8443"
	config, err := LoadConfig(mapLookup(values))
	if err != nil || !config.RemoteAllowHTTP || config.PublicURL != "https://controller.example" {
		t.Fatalf("remote HTTP opt-in: %v", err)
	}
	for field, invalid := range map[string]string{
		"CUELIGHT_CONTROL_REMOTE_ALLOW_HTTP": "maybe",
		"CUELIGHT_CONTROL_PUBLIC_URL":        "http://controller.example",
		"CUELIGHT_CONTROL_REMOTE_PUBLIC_URL": "http://phone.example/screens",
	} {
		bad := cloneEnvironment(values)
		bad[field] = invalid
		if _, err := LoadConfig(mapLookup(bad)); err == nil {
			t.Errorf("accepted invalid %s", field)
		}
	}
}

func TestLoadConfigUsesBoundedDefaults(t *testing.T) {
	config, err := LoadConfig(mapLookup(validConfigEnvironment()))
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}
	if config.ListenAddress != ":8443" {
		t.Fatalf("unexpected defaults: %#v", config)
	}
}

func TestLoadConfigParsesTrustedNetworks(t *testing.T) {
	values := validConfigEnvironment()
	values["CUELIGHT_CONTROL_TRUSTED_NETWORKS"] = " 100.64.0.0/10, fd7a:115c:a1e0::/48,10.1.2.3/8 "
	config, err := LoadConfig(mapLookup(values))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, prefix := range config.TrustedNetworks {
		got = append(got, prefix.String())
	}
	if want := "100.64.0.0/10 fd7a:115c:a1e0::/48 10.0.0.0/8"; strings.Join(got, " ") != want {
		t.Fatalf("trusted networks = %v, want %s", got, want)
	}
	if defaults, _ := LoadConfig(mapLookup(validConfigEnvironment())); len(defaults.TrustedNetworks) != 0 {
		t.Fatalf("trusted networks enabled by default: %v", defaults.TrustedNetworks)
	}
}

func validConfigEnvironment() map[string]string {
	return map[string]string{
		"CUELIGHT_CONTROL_DATABASE_URL":       "postgres://cuelight@localhost/cuelight",
		"CUELIGHT_CONTROL_TLS_CERT_PATH":      "/run/cuelight/server.crt",
		"CUELIGHT_CONTROL_TLS_KEY_PATH":       "/run/cuelight/server.key",
		"CUELIGHT_CONTROL_PUBLISHER_KEY_PATH": "/run/cuelight/publisher.key",
		"CUELIGHT_CONTROL_CAS_PATH":           "/var/lib/cuelight/cas",
		"CUELIGHT_CONTROL_PUBLIC_URL":         "https://controller.example",
	}
}

func cloneEnvironment(source map[string]string) map[string]string {
	copy := make(map[string]string, len(source))
	for key, value := range source {
		copy[key] = value
	}
	return copy
}

func mapLookup(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}
