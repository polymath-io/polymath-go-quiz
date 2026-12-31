package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
)

func Test_ApplyLogFormat(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })

	var out bytes.Buffer
	applyLogFormat("json", &out)
	slog.Info("hello", "key", "value")

	var record map[string]any
	if err := json.Unmarshal(out.Bytes(), &record); err != nil {
		t.Fatalf("logged line %q is not JSON: %v", out.String(), err)
	}
	if record["msg"] != "hello" {
		t.Errorf(`record["msg"] = %v, want "hello"`, record["msg"])
	}

	// Any other format leaves the default logger untouched.
	slog.SetDefault(previous)
	var textOut bytes.Buffer
	applyLogFormat("text", &textOut)
	if slog.Default() != previous {
		t.Error("text format replaced the default logger")
	}
	if textOut.Len() != 0 {
		t.Errorf("text format wrote %q, want nothing", textOut.String())
	}
}
