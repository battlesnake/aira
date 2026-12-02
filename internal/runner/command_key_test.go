package runner

import (
	"strings"
	"testing"
)

func TestNormaliseCommandKey(t *testing.T) {
	cases := []struct {
		argv   []string
		label  string
		key    string
		source CommandKeySource
	}{
		{[]string{"/usr/bin/go", "test", "./..."}, "", "go test", CommandKeyProgramSubcommand},
		{[]string{"go", "-C", "subdir", "test", "./..."}, "", "go test", CommandKeyProgramSubcommand},
		{[]string{"git", "-C", "/tmp/repo", "status"}, "", "git status", CommandKeyProgramSubcommand},
		{[]string{"python3", "-m", "pytest", "-q"}, "", "python3 -m pytest", CommandKeyProgramSubcommand},
		{[]string{"python", "-W", "ignore", "-X", "dev", "--check-hash-based-pycs", "always", "-m", "unittest"}, "", "python -m unittest", CommandKeyProgramSubcommand},
		{[]string{"python3", "-c", "pass"}, "", "python3", CommandKeyProgram},
		{[]string{"python3", "-W", "ignore", "script.py"}, "", "python3", CommandKeyProgram},
		{[]string{"python", "script.py", "sub"}, "", "python", CommandKeyProgram},
		{[]string{"pytest", "-q", "tests/unit"}, "", "pytest", CommandKeyProgram},
		{[]string{"pytest", "-k", "test_auth"}, "", "pytest", CommandKeyProgram},
		{[]string{"pytest", "test_foo.py"}, "", "pytest", CommandKeyProgram},
		{[]string{"cargo", "+nightly", "test"}, "", "cargo test", CommandKeyProgramSubcommand},
		{[]string{"cargo", "+stable", "--color", "always", "--config", "net.offline=true", "--manifest-path", "Cargo.toml", "-Z", "unstable-options", "build"}, "", "cargo build", CommandKeyProgramSubcommand},
		{[]string{"env", "FOO=1", "timeout", "-k", "1s", "5s", "nohup", "cargo", "nextest", "run"}, "", "cargo nextest", CommandKeyProgramSubcommand},
		{[]string{"whale-run", "go", "test", "./..."}, "", "whale-run", CommandKeyProgram},
		{[]string{"./scripts/check.sh", "fast"}, "", "check.sh", CommandKeyProgram},
		{[]string{"go", "test", "./..."}, "unit-fast", "unit-fast", CommandKeyLabel},
	}
	for _, tc := range cases {
		key, source := NormaliseCommandKey(tc.argv, tc.label)
		if key != tc.key || source != tc.source {
			t.Fatalf("NormaliseCommandKey(%q, %q) = (%q, %q), want (%q, %q)", tc.argv, tc.label, key, source, tc.key, tc.source)
		}
	}
}

func TestCommandPreviewRedactsSecretsAndBoundsLength(t *testing.T) {
	got := CommandPreview([]string{"curl", "--token", "secret-val", "API_KEY=xyz", "--header=ok"})
	if strings.Contains(got, "secret-val") || strings.Contains(got, "xyz") {
		t.Fatalf("CommandPreview leaked secret: %q", got)
	}
	if got != "curl --token <redacted> API_KEY=<redacted> --header=ok" {
		t.Fatalf("CommandPreview = %q", got)
	}

	shellGot := CommandPreview([]string{"sh", "-c", "FOO=1 API_KEY=sk-secret --api-token=tok-123 pytest"})
	if strings.Contains(shellGot, "sk-secret") || strings.Contains(shellGot, "tok-123") || !strings.Contains(shellGot, "FOO=1") {
		t.Fatalf("CommandPreview shell string redaction failed: %q", shellGot)
	}

	headerGot := CommandPreview([]string{
		"curl",
		"-H", "Authorization: Bearer secret-jwt",
		"-H", "Cookie: sid=cookie-secret",
		"--header=X-Custom: Bearer inline-secret",
		"-H", "Accept: application/json",
	})
	for _, leaked := range []string{"secret-jwt", "cookie-secret", "inline-secret"} {
		if strings.Contains(headerGot, leaked) {
			t.Fatalf("CommandPreview leaked header secret %q in %q", leaked, headerGot)
		}
	}
	if !strings.Contains(headerGot, "Accept: application/json") {
		t.Fatalf("CommandPreview over-redacted safe header: %q", headerGot)
	}

	urlGot := CommandPreview([]string{"git", "clone", "https://user:secret@host/path"})
	if urlGot != "git clone https://[REDACTED]@host/path" {
		t.Fatalf("CommandPreview URL userinfo = %q, want %q", urlGot, "git clone https://[REDACTED]@host/path")
	}

	shellComposite := CommandPreview([]string{"bash", "-lc", `curl -H "Authorization: Bearer sh-secret" https://u:pw@example.com/p`})
	if strings.Contains(shellComposite, "sh-secret") || strings.Contains(shellComposite, "u:pw") || !strings.Contains(shellComposite, "https://[REDACTED]@example.com/p") {
		t.Fatalf("CommandPreview composite shell redaction failed: %q", shellComposite)
	}

	long := CommandPreview([]string{"cmd", strings.Repeat("a", 300)})
	if len([]rune(long)) != 240 || !strings.HasSuffix(long, "...") {
		t.Fatalf("CommandPreview bound failed: len=%d %q", len([]rune(long)), long)
	}
}

func TestCommandArgvDigestDistinguishesTokenBoundaries(t *testing.T) {
	a := CommandArgvDigest([]string{"a b", "c"})
	b := CommandArgvDigest([]string{"a", "b c"})
	if a == "" || a == b {
		t.Fatalf("CommandArgvDigest collided: %q vs %q", a, b)
	}
}

func TestNormalizedResourceCommandKey(t *testing.T) {
	wtA := NormalizedResourceCommandKey([]string{"env", "FOO=1", "/home/mark/worktrees/wt-a/.venv/bin/pytest", "-k", "test_x"}, "", false)
	wtB := NormalizedResourceCommandKey([]string{"/home/mark/worktrees/wt-b/.venv/bin/pytest", "tests/unit/test_y.py"}, "", false)
	if wtA != "pytest" || wtA != wtB {
		t.Fatalf("worktree variants diverged: wtA=%q wtB=%q, want %q", wtA, wtB, "pytest")
	}
	goA := NormalizedResourceCommandKey([]string{"env", "CGO_ENABLED=0", "/usr/local/go/bin/go", "-C", "/wt/a", "test", "-race", "./internal/runner/..."}, "", false)
	goB := NormalizedResourceCommandKey([]string{"go", "test", "./..."}, "", false)
	if goA != "go test" || goA != goB {
		t.Fatalf("go test variants diverged: goA=%q goB=%q", goA, goB)
	}
	del := NormalizedResourceCommandKey([]string{"pytest", "-q"}, "", true)
	if del != AitestParentSignaturePrefix+"pytest" {
		t.Fatalf("delegate key = %q, want %q", del, AitestParentSignaturePrefix+"pytest")
	}
	if empty := NormalizedResourceCommandKey(nil, "", false); empty != "" {
		t.Fatalf("empty argv key = %q, want empty", empty)
	}
}

func TestEstimateMemoryReserveWithFallback(t *testing.T) {
	exactCold := PeakRSSStats{TotalCount: 1, SampleCount: 1, PeakMax: 512 << 20}
	familyWarm := PeakRSSStats{TotalCount: 5, SampleCount: 5, PeakMax: 2 << 30}
	reserve, ok, basis := EstimateMemoryReserveWithFallback(exactCold, familyWarm, 0)
	if !ok || reserve <= 2<<30 || !strings.HasPrefix(basis, "estimate:family:") {
		t.Fatalf("cold fallback = (%d, %v, %q), want family estimate > 2GiB", reserve, ok, basis)
	}
	exactWarm := PeakRSSStats{TotalCount: 4, SampleCount: 4, PeakMax: 4 << 30}
	reserve, ok, basis = EstimateMemoryReserveWithFallback(exactWarm, familyWarm, 0)
	if !ok || reserve <= 4<<30 || strings.HasPrefix(basis, "estimate:family:") {
		t.Fatalf("warm exact = (%d, %v, %q), want exact estimate > 4GiB", reserve, ok, basis)
	}
	reserve, ok, basis = EstimateMemoryReserveWithFallback(exactCold, PeakRSSStats{}, 0)
	if ok || reserve != 0 || !strings.HasPrefix(basis, "fallback:") {
		t.Fatalf("both cold = (%d, %v, %q), want fallback", reserve, ok, basis)
	}
}
