// Package errorreport sends opt-in, privacy-bounded error and panic reports
// from Cuelight's Go services to an operator-configured OpenTelemetry
// (OTLP/HTTP) collector. It is off unless an installation explicitly turns it
// on with an endpoint; Cuelight has no built-in collector and never reports
// anywhere by default.
package errorreport

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Environment variable suffixes; services prefix them (CUELIGHT_CONTROL_,
// CUELIGHT_PLAYER_).
const (
	SwitchVariable   = "ERROR_REPORTING"
	EndpointVariable = "ERROR_REPORTING_ENDPOINT"
	HeadersVariable  = "ERROR_REPORTING_HEADERS"
)

// DoNotTrackVariable is the cross-tool opt-out (https://consoledonottrack.com).
// When set to 1 or true it turns reporting off whatever the service's own
// setting says.
const DoNotTrackVariable = "DO_NOT_TRACK"

// Policy is an installation's error-reporting choice. The zero value is off.
type Policy struct {
	Enabled bool
	// DoNotTrack records that DO_NOT_TRACK forced reporting off.
	DoNotTrack bool
	// Endpoint is the collector's OTLP/HTTP base URL; reports go to
	// Endpoint + "/v1/logs".
	Endpoint *url.URL
	// Headers carry collector credentials (for example Authorization); they
	// are never printed.
	Headers http.Header
}

// ConfigError reports an invalid error-reporting setting.
type ConfigError struct{ Field, Reason string }

func (err *ConfigError) Error() string {
	return fmt.Sprintf("configuration %s: %s", err.Field, err.Reason)
}

// LoadPolicy reads PREFIX+ERROR_REPORTING (on|off, default off),
// PREFIX+ERROR_REPORTING_ENDPOINT, and PREFIX+ERROR_REPORTING_HEADERS. Turning
// reporting on without a usable endpoint is an error, never a silent no-op.
// DO_NOT_TRACK=1 takes precedence over everything and forces reporting off.
// Endpoint and headers are ignored (and not validated) while reporting is off,
// so revoking consent never depends on them.
func LoadPolicy(lookup func(string) (string, bool), prefix string) (Policy, error) {
	value := func(name string) string {
		raw, _ := lookup(name)
		return strings.TrimSpace(raw)
	}
	switch strings.ToLower(value(DoNotTrackVariable)) {
	case "1", "true", "yes":
		return Policy{DoNotTrack: true}, nil
	}
	switchName, endpointName, headersName := prefix+SwitchVariable, prefix+EndpointVariable, prefix+HeadersVariable
	switch strings.ToLower(value(switchName)) {
	case "", "off", "false", "0":
		return Policy{}, nil
	case "on", "true", "1":
	default:
		return Policy{}, &ConfigError{switchName, "must be on or off"}
	}
	rawEndpoint := value(endpointName)
	if rawEndpoint == "" {
		return Policy{}, &ConfigError{endpointName, fmt.Sprintf("is required when %s=on; Cuelight has no default collector, so set your own OTLP/HTTP endpoint such as https://collector.example:4318", switchName)}
	}
	endpoint, err := url.Parse(rawEndpoint)
	if err != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return Policy{}, &ConfigError{endpointName, "must be an absolute http(s) OTLP/HTTP base URL without credentials, query, or fragment"}
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/")
	endpoint.RawPath = ""
	headers, err := parseHeaders(value(headersName))
	if err != nil {
		return Policy{}, &ConfigError{headersName, err.Error()}
	}
	if len(headers) != 0 && endpoint.Scheme != "https" && !isLoopback(endpoint.Hostname()) {
		return Policy{}, &ConfigError{endpointName, fmt.Sprintf("must use https when %s carries credentials (plain http is allowed only for a loopback collector)", headersName)}
	}
	return Policy{Enabled: true, Endpoint: endpoint, Headers: headers}, nil
}

// parseHeaders accepts the OTEL_EXPORTER_OTLP_HEADERS format: comma-separated
// name=value pairs with percent-encoded values, e.g.
// Authorization=Basic%20dXNlcjp0b2tlbg==.
func parseHeaders(raw string) (http.Header, error) {
	headers := http.Header{}
	if raw == "" {
		return headers, nil
	}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, encoded, ok := strings.Cut(pair, "=")
		name = strings.TrimSpace(name)
		if !ok || !validHeaderName(name) {
			return nil, fmt.Errorf("must be comma-separated name=value pairs (got an entry without a valid header name)")
		}
		if reserved := http.CanonicalHeaderKey(name); reserved == "Host" || reserved == "Content-Type" || reserved == "Content-Length" {
			return nil, fmt.Errorf("must not set %s", reserved)
		}
		decoded, err := url.PathUnescape(strings.TrimSpace(encoded))
		if err != nil || strings.ContainsAny(decoded, "\r\n\x00") {
			return nil, fmt.Errorf("value for %s must be percent-encoded without line breaks", http.CanonicalHeaderKey(name))
		}
		headers.Add(name, decoded)
	}
	return headers, nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, character := range name {
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", character)) {
			return false
		}
	}
	return true
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Target is the OTLP/HTTP logs URL reports are posted to.
func (policy Policy) Target() string {
	if policy.Endpoint == nil {
		return ""
	}
	target := *policy.Endpoint
	target.Path += "/v1/logs"
	return target.String()
}

// Describe is a one-line, credential-free summary for logs and status output.
func (policy Policy) Describe() string {
	if policy.DoNotTrack {
		return "off (DO_NOT_TRACK is set; nothing is sent)"
	}
	if !policy.Enabled {
		return "off (nothing is sent)"
	}
	description := "on, sending to " + policy.Target()
	if len(policy.Headers) != 0 {
		names := make([]string, 0, len(policy.Headers))
		for name := range policy.Headers {
			names = append(names, name+"=<redacted>")
		}
		slices.Sort(names)
		description += " with headers " + strings.Join(names, ", ")
	}
	return description
}
