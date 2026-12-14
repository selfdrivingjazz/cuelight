package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	operator "github.com/selfdrivingjazz/cuelight/internal/client"
)

func TestCompositionCommandsRejectAmbiguousDestructiveTargets(t *testing.T) {
	for _, args := range [][]string{
		{"assignment", "set", "--media-id", "media", "--composition-id", "layout", "--expected-generation", "0", "--if-match", `"generation-0"`, "screen"},
		{"assignment", "set", "--playlist-id", "playlist", "--composition-id", "layout", "--expected-generation", "0", "--if-match", `"generation-0"`, "screen"},
		{"play", "--media", "media", "--composition", "layout", "screen"},
		{"placement", "post", "--zone", "banner", "--ttl", "10", "--text", "hello", "--url", "https://example.test", "screen"},
		{"placement", "post", "--zone", "banner", "--ttl", "0", "--text", "hello", "screen"},
		{"placement", "clear", "--id", "old", "--all", "screen"},
		{"placement", "clear", "screen"},
		{"placement", "revoke-token", "screen"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stderr bytes.Buffer
			code := run(context.Background(), args, commandIO{stdin: strings.NewReader(""), stdout: io.Discard, stderr: &stderr})
			if code != exitUsage {
				t.Fatalf("code=%d stderr=%s; invalid target must fail before configuration or network access", code, &stderr)
			}
		})
	}
}

func TestCompositionInputRejectsTrailingDocumentAndUnknownLayoutFields(t *testing.T) {
	for _, input := range []string{
		`{"name":"First","width":1920,"height":1080,"layers":[]} {"name":"Unintended second layout"}`,
		`{"name":"Screen","widht":1920,"height":1080,"layers":[]}`,
		`{"name":"Screen","width":1920,"height":1080,"layers":[]} trailing`,
	} {
		var value operator.CompositionInput
		if err := readCompositionInput("-", strings.NewReader(input), &value); err == nil {
			t.Fatalf("accepted ambiguous composition input %q", input)
		}
	}
}
