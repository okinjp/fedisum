package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeCheckConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunCheck(t *testing.T) {
	t.Setenv("FEDISUM_SECRET", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	good := writeCheckConfig(t, `{"base_url":"https://sum.example","allowed_hosts":["misskey.example"],`+
		`"providers":[{"name":"l","base_url":"http://127.0.0.1:11434/v1","model":"m","local":true}]}`)
	var out bytes.Buffer
	if code := runCheck(good, false, &out); code != 0 {
		t.Fatalf("good config exit %d:\n%s", code, out.String())
	}
	for _, want := range []string{
		"listen: 127.0.0.1:8080",
		"schema version of this build: 5 (the database's: fedisum migrate -dry-run)",
		"base_url: https://sum.example",
		"allowed_hosts: misskey.example",
		"group_enabled: true",
		"retention: result 7d",
		"bot: off",
		"sizes (from the first provider of each step): map l input 6000 / output 1500",
		"map requests in flight per step: up to 1 (parallel: auto",
		"chunk_notes: auto, 75 notes",
		"FEDISUM_SECRET: set",
		"check: ok",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), strings.Repeat("k", 32)) {
		t.Error("secret value leaked into check output")
	}

	// Warnings pass without -strict and fail with it.
	warn := writeCheckConfig(t, `{"base_url":"https://sum.example",`+
		`"providers":[{"name":"l","base_url":"http://127.0.0.1:11434/v1","model":"m","local":true}]}`)
	out.Reset()
	if code := runCheck(warn, false, &out); code != 0 || !strings.Contains(out.String(), "warning: allowed_hosts is empty") {
		t.Errorf("warning config exit %d:\n%s", code, out.String())
	}
	out.Reset()
	if code := runCheck(warn, true, &out); code != 1 {
		t.Errorf("-strict exit %d:\n%s", code, out.String())
	}

	// Unknown keys are errors.
	bad := writeCheckConfig(t, `{"base_url":"https://sum.example","rpmm":2,`+
		`"providers":[{"name":"l","base_url":"http://127.0.0.1:11434/v1","model":"m","local":true}]}`)
	out.Reset()
	if code := runCheck(bad, false, &out); code != 1 || !strings.Contains(out.String(), "error: rpmm: unknown key") {
		t.Errorf("unknown key exit %d:\n%s", code, out.String())
	}

	// A missing file is an error, not a panic.
	out.Reset()
	if code := runCheck(filepath.Join(t.TempDir(), "nope.json"), false, &out); code != 1 {
		t.Errorf("missing file exit %d:\n%s", code, out.String())
	}
}
