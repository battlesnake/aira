package main

import (
	"strings"
	"testing"
)

// verifies: AIRA-136 — the CLI face accepts --cpu-timeout on `confine` alongside
// --timeout, once, and rejects duplicates or missing values.
func TestAIRA136CLIAcceptsCPUTimeoutOnce(t *testing.T) {
	t.Parallel()
	argv, options, err := parseArgs("confine", []string{"--cpu-timeout", "10m", "--timeout", "30m", "--", "suite"})
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) != 1 || argv[0] != "suite" || options["cpu-timeout"] != "10m" || options["timeout"] != "30m" {
		t.Fatalf("argv=%#v options=%#v", argv, options)
	}
	if _, _, err := parseArgs("confine", []string{"--cpu-timeout", "1m", "--cpu-timeout", "2m", "--", "suite"}); err == nil ||
		!strings.HasPrefix(err.Error(), "E_CONFINE_ARGUMENT_INVALID:") {
		t.Fatalf("a duplicate --cpu-timeout was accepted: err=%v", err)
	}
	if _, _, err := parseArgs("confine", []string{"--cpu-timeout", "--", "suite"}); err == nil {
		t.Fatal("--cpu-timeout was accepted without a value")
	}
}

// verifies: AIRA-386 — the CLI face accepts --cpus <0..N> and --no-cpu-env on
// `confine` launches, and rejects negative, non-integer, plus-prefixed,
// duplicate, missing-value, or management-mode invocations with E_CONFINE_ARGUMENT_INVALID.
func TestAIRA386CLIConfineCPUsAndNoCPUEnv(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"0", "1", "8", "64"} {
		argv, options, err := parseArgs("confine", []string{"--cpus", raw, "--no-cpu-env", "--", "cargo", "test"})
		if err != nil {
			t.Fatalf("--cpus %s failed: %v", raw, err)
		}
		if len(argv) != 2 || argv[0] != "cargo" || options["cpus"] != raw || options["no-cpu-env"] != "true" {
			t.Fatalf("--cpus %s: argv=%#v options=%#v", raw, argv, options)
		}
	}

	invalidCases := [][]string{
		{"--cpus", "-1", "--", "suite"},
		{"--cpus", "1.5", "--", "suite"},
		{"--cpus", "+2", "--", "suite"},
		{"--cpus", "abc", "--", "suite"},
		{"--cpus", "", "--", "suite"},
		{"--cpus", "--", "suite"},
		{"--cpus", "2", "--cpus", "4", "--", "suite"},
		{"--no-cpu-env", "--no-cpu-env", "--", "suite"},
		{"--cpus", "4", "--list"},
		{"--no-cpu-env", "--list"},
	}
	for _, args := range invalidCases {
		if _, _, err := parseArgs("confine", args); err == nil || !strings.HasPrefix(err.Error(), "E_CONFINE_ARGUMENT_INVALID:") {
			t.Fatalf("parseArgs(confine, %#v) err=%v, want E_CONFINE_ARGUMENT_INVALID", args, err)
		}
	}
}
