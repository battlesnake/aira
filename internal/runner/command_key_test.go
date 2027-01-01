package runner

import (
	"math/rand/v2"
	"strings"
	"testing"
)

func TestNormaliseCommandKey(t *testing.T) {
	cases := []struct {
		argv   []string
		key    string
		source CommandKeySource
	}{
		{[]string{"/usr/bin/go", "test", "./..."}, "go test", CommandKeyProgramSubcommand},
		{[]string{"go", "-C", "subdir", "test", "./..."}, "go test", CommandKeyProgramSubcommand},
		{[]string{"git", "-C", "/tmp/repo", "status"}, "git status", CommandKeyProgramSubcommand},
		{[]string{"python3", "-m", "pytest", "-q"}, "python3 -m pytest", CommandKeyProgramSubcommand},
		{[]string{"python", "-W", "ignore", "-X", "dev", "--check-hash-based-pycs", "always", "-m", "unittest"}, "python -m unittest", CommandKeyProgramSubcommand},
		{[]string{"python3", "-c", "pass"}, "python3", CommandKeyProgram},
		{[]string{"python3", "-I", "-c", "import sys"}, "python3", CommandKeyProgram},
		{[]string{"python3", "-W", "ignore", "script.py"}, "python3 script.py", CommandKeyProgramSubcommand},
		{[]string{"python", "script.py", "sub"}, "python script.py", CommandKeyProgramSubcommand},
		{[]string{"python3", "/home/mark/wt-a/tools/wall_golden.py", "--fast"}, "python3 wall_golden.py", CommandKeyProgramSubcommand},
		{[]string{"python3.12", "-m", "pytest", "-q"}, "python3.12 -m pytest", CommandKeyProgramSubcommand},
		{[]string{"python3.12", "/tmp/work/check.py"}, "python3.12 check.py", CommandKeyProgramSubcommand},
		{[]string{"python3.12", "-c", "pass"}, "python3.12", CommandKeyProgram},
		{[]string{"bash", "-lc", "echo hi"}, "bash", CommandKeyProgram},
		{[]string{"sh", "-c", "echo hi"}, "sh", CommandKeyProgram},
		{[]string{"codex", "exec", "-o", "/tmp/out.txt"}, "codex", CommandKeyProgram},
		{[]string{"make", "doc-readers"}, "make doc-readers", CommandKeyProgramSubcommand},
		{[]string{"pytest", "-q", "tests/unit"}, "pytest", CommandKeyProgram},
		{[]string{"pytest", "-k", "test_auth"}, "pytest", CommandKeyProgram},
		{[]string{"pytest", "test_foo.py"}, "pytest", CommandKeyProgram},
		{[]string{"cargo", "+nightly", "test"}, "cargo test", CommandKeyProgramSubcommand},
		{[]string{"cargo", "+stable", "--color", "always", "--config", "net.offline=true", "--manifest-path", "Cargo.toml", "-Z", "unstable-options", "build"}, "cargo build", CommandKeyProgramSubcommand},
		{[]string{"env", "FOO=1", "timeout", "-k", "1s", "5s", "nohup", "cargo", "nextest", "run"}, "cargo nextest", CommandKeyProgramSubcommand},
		{[]string{"whale-run", "go", "test", "./..."}, "whale-run", CommandKeyProgram},
		{[]string{"./scripts/check.sh", "fast"}, "check.sh", CommandKeyProgram},
	}
	for _, tc := range cases {
		key, source := NormaliseCommandKey(tc.argv)
		if key != tc.key || source != tc.source {
			t.Fatalf("NormaliseCommandKey(%q) = (%q, %q), want (%q, %q)", tc.argv, key, source, tc.key, tc.source)
		}
	}
}

func TestFormatArgvPreviewRedactsSecretsAndBoundsLength(t *testing.T) {
	got := FormatArgvPreview([]string{"curl", "--token", "secret-val", "API_KEY=xyz", "--header=ok"})
	if strings.Contains(got, "secret-val") || strings.Contains(got, "xyz") {
		t.Fatalf("FormatArgvPreview leaked secret: %q", got)
	}
	if got != "curl --token <redacted> API_KEY=<redacted> --header=ok" {
		t.Fatalf("FormatArgvPreview = %q", got)
	}

	shellGot := FormatArgvPreview([]string{"sh", "-c", "FOO=1 API_KEY=sk-secret --api-token=tok-123 pytest"})
	if strings.Contains(shellGot, "sk-secret") || strings.Contains(shellGot, "tok-123") || !strings.Contains(shellGot, "FOO=1") {
		t.Fatalf("FormatArgvPreview shell string redaction failed: %q", shellGot)
	}

	headerGot := FormatArgvPreview([]string{
		"curl",
		"-H", "Authorization: Bearer secret-jwt",
		"-H", "Cookie: sid=cookie-secret",
		"--header=X-Custom: Bearer inline-secret",
		"-H", "Accept: application/json",
	})
	for _, leaked := range []string{"secret-jwt", "cookie-secret", "inline-secret"} {
		if strings.Contains(headerGot, leaked) {
			t.Fatalf("FormatArgvPreview leaked header secret %q in %q", leaked, headerGot)
		}
	}
	if !strings.Contains(headerGot, "Accept: application/json") {
		t.Fatalf("FormatArgvPreview over-redacted safe header: %q", headerGot)
	}

	urlGot := FormatArgvPreview([]string{"git", "clone", "https://user:secret@host/path"})
	if urlGot != "git clone https://[REDACTED]@host/path" {
		t.Fatalf("FormatArgvPreview URL userinfo = %q, want %q", urlGot, "git clone https://[REDACTED]@host/path")
	}

	shellComposite := FormatArgvPreview([]string{"bash", "-lc", `curl -H "Authorization: Bearer sh-secret" https://u:pw@example.com/p`})
	if strings.Contains(shellComposite, "sh-secret") || strings.Contains(shellComposite, "u:pw") || !strings.Contains(shellComposite, "https://[REDACTED]@example.com/p") {
		t.Fatalf("FormatArgvPreview composite shell redaction failed: %q", shellComposite)
	}

	long := FormatArgvPreview([]string{"cmd", strings.Repeat("a", 300)})
	if len([]rune(long)) != maxArgvPreviewRunes+len("...") || !strings.HasSuffix(long, "...") {
		t.Fatalf("FormatArgvPreview bound failed: len=%d %q", len([]rune(long)), long)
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
	wtA := NormalizedResourceCommandKey([]string{"env", "FOO=1", "/home/mark/worktrees/wt-a/.venv/bin/pytest", "-k", "test_x"}, false)
	wtB := NormalizedResourceCommandKey([]string{"/home/mark/worktrees/wt-b/.venv/bin/pytest", "tests/unit/test_y.py"}, false)
	if wtA != "pytest" || wtA != wtB {
		t.Fatalf("worktree variants diverged: wtA=%q wtB=%q, want %q", wtA, wtB, "pytest")
	}
	goA := NormalizedResourceCommandKey([]string{"env", "CGO_ENABLED=0", "/usr/local/go/bin/go", "-C", "/wt/a", "test", "-race", "./internal/runner/..."}, false)
	goB := NormalizedResourceCommandKey([]string{"go", "test", "./..."}, false)
	if goA != "go test" || goA != goB {
		t.Fatalf("go test variants diverged: goA=%q goB=%q", goA, goB)
	}
	del := NormalizedResourceCommandKey([]string{"pytest", "-q"}, true)
	if del != AitestParentSignaturePrefix+"pytest" {
		t.Fatalf("delegate key = %q, want %q", del, AitestParentSignaturePrefix+"pytest")
	}
	if empty := NormalizedResourceCommandKey(nil, false); empty != "" {
		t.Fatalf("empty argv key = %q, want empty", empty)
	}

	// WP-4c: bare generic shells and interpreters must not produce a shared
	// repo-wide command_key fallback that pools unrelated inline scripts.
	for _, argv := range [][]string{
		{"sh", "-c", "echo a"},
		{"/bin/bash", "-lc", "make foo"},
		{"zsh", "-c", "pytest"},
		{"dash", "-c", "true"},
		{"python", "-c", "print(1)"},
		{"python3", "-I", "-c", "import os"},
		{"/usr/bin/python3.12", "-c", "pass"},
		{"python3"},
		{"python3", "-"},
		{"env", "FOO=1", "bash", "-c", "echo hi"},
	} {
		if got := NormalizedResourceCommandKey(argv, false); got != "" {
			t.Fatalf("NormalizedResourceCommandKey(%q) = %q, want empty (bare generic shell/interpreter)", argv, got)
		}
		if got := NormalizedResourceCommandKey(argv, true); got != "" {
			t.Fatalf("NormalizedResourceCommandKey(%q, delegate=true) = %q, want empty", argv, got)
		}
	}

	// Specific python3 -m <mod>, python3 <script.py>, make/cargo/go/codex keep working.
	pyScriptA := NormalizedResourceCommandKey([]string{"/wt/a/.venv/bin/python3", "-u", "/wt/a/tools/wall_golden.py", "--out", "1"}, false)
	pyScriptB := NormalizedResourceCommandKey([]string{"python3", "tools/wall_golden.py", "--out", "2"}, false)
	if pyScriptA != "python3 wall_golden.py" || pyScriptA != pyScriptB {
		t.Fatalf("python3 script keys = (%q, %q), want %q", pyScriptA, pyScriptB, "python3 wall_golden.py")
	}
	if got := NormalizedResourceCommandKey([]string{"python3", "-m", "pytest", "-q"}, false); got != "python3 -m pytest" {
		t.Fatalf("python3 -m pytest key = %q, want %q", got, "python3 -m pytest")
	}
	if got := NormalizedResourceCommandKey([]string{"make", "-j4", "doc-readers"}, false); got != "make doc-readers" {
		t.Fatalf("make target key = %q, want %q", got, "make doc-readers")
	}
	if got := NormalizedResourceCommandKey([]string{"cargo", "test", "--lib"}, false); got != "cargo test" {
		t.Fatalf("cargo test key = %q, want %q", got, "cargo test")
	}
	if got := NormalizedResourceCommandKey([]string{"codex", "exec", "-o", "/tmp/rand.txt"}, false); got != "codex" {
		t.Fatalf("codex key = %q, want %q", got, "codex")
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

// verifies: AIRA-438 — whatever RedactArgv changes, the signature says it hides a value, so
// no two command lines share one unnoticed; and a command line it leaves alone hides
// nothing. Mutation: a redaction that writes another mark, or a mark not looked for.
func TestSignatureHidesAValueWheneverRedactionChangesIt(t *testing.T) {
	words := []string{"git", "--token", "--token=a", "KEY=a;", "'KEY=a b'", "-H", "-HCookie: a", "--header=Authorization: b", "Authorization: Bearer c",
		"x=Bearer d", "bearer", "https://u:p@host/x", "https://host/x", "run --password a", `"--auth 'b c'"`, "sh -c 'X_SECRET=1 y'", "plain", "a=b", ""}
	random := rand.New(rand.NewPCG(4, 38))
	changed, kept := 0, 0
	for range 50_000 {
		argv := []string{"cmd"}
		for range 1 + random.IntN(4) {
			argv = append(argv, words[random.IntN(len(words))])
		}
		signature, err := ResourceSignature(nil, nil, argv)
		if err != nil {
			t.Fatal(err)
		}
		differs := signature != strings.Join(argv, "\x00")
		if differs != SignatureHidesAValue(signature) {
			t.Fatalf("%q: redacted=%v, but SignatureHidesAValue=%v for %q", argv, differs, !differs, signature)
		}
		if differs {
			changed++
		} else {
			kept++
		}
	}
	if changed == 0 || kept == 0 {
		t.Fatalf("%d redacted and %d plain command lines: both are needed", changed, kept)
	}
}

// verifies: AIRA-418 — a shell word whose only whitespace is inside quotes used to
// recurse until the stack overflowed, which would have crashed every launch of
// such a script once the redactor was called; its contents are still redacted.
func TestRedactArgvTerminatesOnQuotedShellWords(t *testing.T) {
	for _, tc := range []struct{ script, want string }{
		{`X='a b'`, `X='a b'`},
		{`X="a b`, `X="a b`},
		{`echo;'curl --token abc'`, `echo;'curl --token <redacted>'`},
		{`--opts="-k x API_KEY=abc"`, `--opts="-k x API_KEY=<redacted>"`},
		{`"a b"'c d'`, `"a b"'c d'`},
	} {
		if got := RedactArgv([]string{"sh", "-c", tc.script})[2]; got != tc.want {
			t.Errorf("RedactArgv(%s) = %s, want %s", tc.script, got, tc.want)
		}
	}
	random := rand.New(rand.NewPCG(1, 2))
	const alphabet = `ab '"\=-: ;`
	for range 200_000 {
		script := make([]byte, 1+random.IntN(12))
		for i := range script {
			script[i] = alphabet[random.IntN(len(alphabet))]
		}
		if got := RedactArgv([]string{string(script)}); got[0] != string(script) {
			t.Fatalf("RedactArgv(%q) = %q, but it holds no secret", script, got[0])
		}
	}
}

// verifies: AIRA-447 — the signature and the command-key family a launch is admitted and
// recorded under come from its command line and --delegate-ram alone (the function takes
// nothing else, so a --label cannot reach them), and --delegate-ram namespaces BOTH keys so
// a parent scope never reads whole-job history of the same command line. Goldens, so a
// mutation that drops either namespace or keys a generic shell fails here. Mutation:
// ConfineHistoryKeys computing the command key with delegateRAM=false.
func TestConfineHistoryKeysComeFromTheCommandLine(t *testing.T) {
	const parent = AitestParentSignaturePrefix
	for _, test := range []struct {
		argv           []string
		delegate       bool
		signature, key string
	}{
		{[]string{"make", "-j16", "all"}, false, "make\x00-j16\x00all", "make all"},
		{[]string{"make", "-j16", "all"}, true, parent + "make\x00-j16\x00all", parent + "make all"},
		{[]string{"/usr/bin/go", "test", "./..."}, true, parent + "/usr/bin/go\x00test\x00./...", parent + "go test"},
		{[]string{"bash", "-c", "make -j16 all"}, false, "bash\x00-c\x00make -j16 all", ""},
		{[]string{"bash", "-c", "make -j16 all"}, true, parent + "bash\x00-c\x00make -j16 all", ""},
		{nil, true, "", ""},
	} {
		signature, key := ConfineHistoryKeys(test.argv, test.delegate)
		if signature != test.signature || key != test.key {
			t.Fatalf("ConfineHistoryKeys(%q, %v) = (%q, %q), want (%q, %q)",
				test.argv, test.delegate, signature, key, test.signature, test.key)
		}
	}
}
