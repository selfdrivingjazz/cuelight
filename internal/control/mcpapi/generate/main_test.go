package main

import (
	"bytes"
	"os"
	"testing"
)

func TestManifest(t *testing.T) {
	checkedIn, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(checkedIn, manifest()) {
		t.Fatal("MCP inventory changed: review policies and run go generate ./internal/control/mcpapi")
	}
}
