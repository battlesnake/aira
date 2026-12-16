package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/domain"
	"aira/internal/entry"
	"aira/internal/gitcontext"
)

// verifies: AIRA-394, AIRA-399, AIRA-401, AIRA-403

func initSchema1Repo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	airaDir := filepath.Join(dir, ".aira")
	if err := os.MkdirAll(airaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"schema":1,"project":{"slug":"s1","prefixes":["SA"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	if err := os.WriteFile(filepath.Join(airaDir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", dir, "init", "-q", ".")
	cmd.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return dir
}

// TestEntryVerbsOnSchema1FallThrough verifies that schema-1 projects (both
// valid and broken) keep their exact pre-entry-v1 refusals and exit codes when
// entry verb names are typed (W3, R2).
func TestEntryVerbsOnSchema1FallThrough(t *testing.T) {
	configs := []struct {
		name string
		cfg  string
	}{
		{
			name: "valid-schema1",
			cfg:  `{"schema":1,"project":{"slug":"s1","prefixes":["SA"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
		},
		{
			name: "broken-lease-ttl",
			cfg:  `{"schema":1,"project":{"slug":"proj","prefixes":["BL"]},"lease":{"ttl_seconds":10}}`,
		},
		{
			name: "broken-unknown-field",
			cfg:  `{"schema":1,"project":{"slug":"proj","prefixes":["BL"]},"foo":1}`,
		},
		{
			name: "broken-store-null",
			cfg:  `{"schema":1,"project":{"slug":"proj","prefixes":["BL"]},"store":null}`,
		},
	}

	for _, cfgCase := range configs {
		t.Run(cfgCase.name, func(t *testing.T) {
			repo := initSchema1Repo(t)
			if err := os.WriteFile(filepath.Join(repo, ".aira", "config"), []byte(cfgCase.cfg+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cases := []struct {
				name     string
				argv     []string
				wantCode string
			}{
				{
					name:     "refs XX-1",
					argv:     []string{"--scope-dir", repo, "refs", "XX-1"},
					wantCode: "E_UNKNOWN_VERB",
				},
				{
					name:     "note XX-1",
					argv:     []string{"--scope-dir", repo, "note", "XX-1"},
					wantCode: "E_UNKNOWN_VERB",
				},
				{
					name:     "check --store",
					argv:     []string{"--scope-dir", repo, "check", "--store"},
					wantCode: "E_SELECTOR_INVALID",
				},
				{
					name:     "list --all",
					argv:     []string{"--scope-dir", repo, "list", "--all"},
					wantCode: "E_SELECTOR_INVALID",
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var stdout, stderr bytes.Buffer
					exit := RunWithDispatcher(tc.argv, &stdout, &stderr, failDispatcher{t})
					if exit != 2 {
						t.Fatalf("%q exit=%d, want 2 (stdout=%q stderr=%q)", tc.argv, exit, stdout.String(), stderr.String())
					}
					var env struct {
						OK   bool   `json:"ok"`
						Code string `json:"code"`
					}
					if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
						t.Fatalf("%q invalid JSON: %v (%q)", tc.argv, err, stdout.String())
					}
					if env.OK || env.Code != tc.wantCode {
						t.Fatalf("%q envelope ok=%v code=%q, want ok=false code=%q", tc.argv, env.OK, env.Code, tc.wantCode)
					}
				})
			}
		})
	}
}

// TestHelpListsEntryVerbs checks that `aira help` exposes the entry-v1 rows on
// both the terminal (renderHelp) and piped JSON paths, and that verbHelpResponse
// returns the expected schema-1 + entry-v1 rows for show, list, check, and refs.
func TestHelpListsEntryVerbs(t *testing.T) {
	// 1. Piped JSON path (`aira help`).
	var jsonOut, jsonErr bytes.Buffer
	if exit := RunWithDispatcher([]string{"help"}, &jsonOut, &jsonErr, failDispatcher{t}); exit != 0 {
		t.Fatalf("aira help (JSON) exit=%d stderr=%q", exit, jsonErr.String())
	}
	var env struct {
		OK   bool                `json:"ok"`
		Code string              `json:"code"`
		Data []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &env); err != nil || !env.OK {
		t.Fatalf("aira help JSON decode err=%v out=%q", err, jsonOut.String())
	}
	foundEntry := map[string]map[string]string{}
	for _, row := range env.Data {
		if row["store"] == domain.EntryFormatV1 {
			foundEntry[row["verb"]] = row
		}
	}
	for _, verb := range []string{"show", "list", "check", "refs", "create", "set", "mv", "note"} {
		row, ok := foundEntry[verb]
		if !ok {
			t.Fatalf("aira help JSON missing entry-v1 row for %q", verb)
		}
		if row["exits"] != entry.ExitRuleLine() || row["usage"] == "" || row["summary"] == "" {
			t.Fatalf("aira help JSON malformed entry row for %q: %#v", verb, row)
		}
	}

	// 2. Terminal path (`renderHelp`).
	var termOut terminalBuffer
	var termErr bytes.Buffer
	if exit := RunWithDispatcher([]string{"help"}, &termOut, &termErr, failDispatcher{t}); exit != 0 {
		t.Fatalf("aira help (terminal) exit=%d stderr=%q", exit, termErr.String())
	}
	out := termOut.String()
	if !strings.Contains(out, "Entry store verbs (schema 2)") {
		t.Fatalf("terminal help missing schema-2 heading:\n%s", out)
	}
	if strings.Count(out, entry.ExitRuleLine()) != 1 {
		t.Fatalf("terminal help should contain ExitRuleLine exactly once (got %d):\n%s", strings.Count(out, entry.ExitRuleLine()), out)
	}
	for _, needle := range []string{"show <ID>...", "list [query...]", "check --store", "refs <ID>", "create <PREFIX>", "set <ID>", "mv <ID>", "note <ID>"} {
		if !strings.Contains(out, needle) {
			t.Fatalf("terminal help missing %q:\n%s", needle, out)
		}
	}

	// 3. verbHelpResponse for show, list, check, create, set, mv (both schema-1 and entry-v1) and refs, note (entry-v1 alone).
	for _, verb := range []string{"show", "list", "check", "create", "set", "mv"} {
		resp, ok := verbHelpResponse(verb)
		if !ok {
			t.Fatalf("verbHelpResponse(%q) not found", verb)
		}
		rows := resp.Data.([]map[string]string)
		if len(rows) < 2 {
			t.Fatalf("verbHelpResponse(%q) len=%d, want >= 2", verb, len(rows))
		}
		last := rows[len(rows)-1]
		if last["verb"] != verb || last["store"] != domain.EntryFormatV1 || last["exits"] == "" {
			t.Fatalf("verbHelpResponse(%q) last row = %#v", verb, last)
		}
	}
	for _, verb := range []string{"refs", "note"} {
		vResp, ok := verbHelpResponse(verb)
		if !ok {
			t.Fatalf("verbHelpResponse(%s) not found", verb)
		}
		vRows := vResp.Data.([]map[string]string)
		if len(vRows) != 1 || vRows[0]["verb"] != verb || vRows[0]["store"] != domain.EntryFormatV1 {
			t.Fatalf("verbHelpResponse(%s) = %#v", verb, vRows)
		}
	}
}

func initSchema2ConformanceRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	airaDir := filepath.Join(dir, ".aira")
	ledgerDir := filepath.Join(dir, "docs", "ledger")
	if err := os.MkdirAll(airaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ledgerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	confDir := filepath.Join("..", "..", "conformance", "entry-v1")
	cfgBytes, err := os.ReadFile(filepath.Join(confDir, "config.json"))
	if err != nil {
		t.Fatalf("read conformance config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(airaDir, "config"), cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	exDir := filepath.Join(confDir, "examples", "docs", "ledger")
	entries, err := os.ReadDir(exDir)
	if err != nil {
		t.Fatalf("read conformance examples: %v", err)
	}
	for _, de := range entries {
		data, err := os.ReadFile(filepath.Join(exDir, de.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ledgerDir, de.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGitCLI := func(args ...string) {
		t.Helper()
		full := append([]string{
			"-C", dir,
			"-c", "user.name=tester",
			"-c", "user.email=tester@invalid",
			"-c", "commit.gpgsign=false",
			"-c", "init.defaultBranch=master",
		}, args...)
		cmd := exec.Command("git", full...)
		cmd.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGitCLI("init", "-q", ".")
	runGitCLI("add", "-A")
	runGitCLI("commit", "-q", "-m", "seed")
	return dir
}

// verifies: AIRA-394, AIRA-396, AIRA-398, AIRA-399
// TestEntryCLIEndToEndW3W4W9W5 exercises the full CLI surface for W3, W4, W9,
// and W5 against the conformance schema-2 repository with failDispatcher (no
// daemon or state.db) and verifies zero implied-prefix leaks, config-error
// passthrough, --scope-dir on a detached worktree, unset HOME/XDG_STATE_HOME,
// paging, and refs.
func TestEntryCLIEndToEndW3W4W9W5(t *testing.T) {
	repo := initSchema2ConformanceRepo(t)
	privateState := t.TempDir()
	privateRun := t.TempDir()
	t.Setenv("XDG_STATE_HOME", privateState)
	t.Setenv("XDG_RUNTIME_DIR", privateRun)

	runCLI := func(argv ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		exit := RunWithDispatcher(argv, &stdout, &stderr, failDispatcher{t})
		return exit, stdout.String(), stderr.String()
	}

	// W3: show, canonicalisation, partial missing, list, check --store, --by refusal.
	exit, out, _ := runCLI("--scope-dir", repo, "show", "bl-4657", "IN-4B")
	if exit != 0 || !strings.Contains(out, `"BL-4657"`) || !strings.Contains(out, `"IN-4b"`) {
		t.Fatalf("show canonical exit=%d out=%s", exit, out)
	}
	exit, out, _ = runCLI("--scope-dir", repo, "show", "BL-4657", "BL-99999")
	if exit != 2 || !strings.Contains(out, `"E_NOT_FOUND"`) || !strings.Contains(out, `"BL-99999"`) || !strings.Contains(out, `"BL-4657"`) {
		t.Fatalf("show partial missing exit=%d out=%s", exit, out)
	}
	exit, out, _ = runCLI("--scope-dir", repo, "check", "--store")
	if exit != 0 || !strings.Contains(out, `"PASS"`) || !strings.Contains(out, `"problems":[]`) {
		t.Fatalf("check --store clean exit=%d out=%s", exit, out)
	}
	exit, out, _ = runCLI("--scope-dir", repo, "list", "--by", "class")
	if exit != 2 || !strings.Contains(out, `"E_SELECTOR_INVALID"`) || !strings.Contains(out, "usage: aira list") {
		t.Fatalf("list --by class exit=%d out=%s", exit, out)
	}

	// W3: show vs list --all --fields class,path,fields,title,body,problems byte equality.
	exit, showOut, _ := runCLI("--scope-dir", repo, "show", "BL-4657")
	if exit != 0 {
		t.Fatalf("show BL-4657 exit=%d", exit)
	}
	exit, listOut, _ := runCLI("--scope-dir", repo, "list", "--all", "--fields", "class,path,fields,title,body,problems")
	if exit != 0 {
		t.Fatalf("list --fields exit=%d", exit)
	}
	var showEnv struct {
		Data struct {
			Rows []json.RawMessage `json:"rows"`
		} `json:"data"`
	}
	var listEnv struct {
		Data struct {
			Rows []json.RawMessage `json:"rows"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(showOut), &showEnv); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(listOut), &listEnv); err != nil {
		t.Fatal(err)
	}
	foundMatch := false
	for _, r := range listEnv.Data.Rows {
		if string(r) == string(showEnv.Data.Rows[0]) {
			foundMatch = true
			break
		}
	}
	if !foundMatch {
		t.Fatalf("list --fields row did not match show row byte-for-byte:\nshow=%s", showEnv.Data.Rows[0])
	}

	// W3: bare container (HOME and XDG_STATE_HOME unset).
	t.Run("bare_container_no_home_or_xdg", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_STATE_HOME", "")
		if err := os.Unsetenv("HOME"); err != nil {
			t.Fatal(err)
		}
		if err := os.Unsetenv("XDG_STATE_HOME"); err != nil {
			t.Fatal(err)
		}
		for _, argv := range [][]string{
			{"--scope-dir", repo, "show", "BL-683"},
			{"--scope-dir", repo, "list", "--all"},
			{"--scope-dir", repo, "check", "--store"},
		} {
			rc, o, e := runCLI(argv...)
			if rc != 0 {
				t.Fatalf("bare container %v exit=%d out=%s err=%s", argv, rc, o, e)
			}
		}
		// O1: guarded verbs with HOME and XDG_STATE_HOME unset exit 2 E_ENTRY_UNSUPPORTED (not exit 4 E_DAEMON_UNAVAILABLE).
		rcReady, outReady, errReady := runCLI("--scope-dir", repo, "ready")
		if rcReady != 2 || !strings.Contains(outReady, `"E_ENTRY_UNSUPPORTED"`) {
			t.Fatalf("bare container ready exit=%d out=%s err=%s, want exit 2 E_ENTRY_UNSUPPORTED", rcReady, outReady, errReady)
		}
		// O3: grep refusal prints configured store.dir (-- docs/ledger) even with HOME/XDG unset.
		rcGrep, outGrep, errGrep := runCLI("--scope-dir", repo, "grep", "BL-683")
		if rcGrep != 2 || !strings.Contains(outGrep, `"E_ENTRY_UNSUPPORTED"`) || !strings.Contains(outGrep, "-- docs/ledger") {
			t.Fatalf("bare container grep exit=%d out=%s err=%s, want exit 2 E_ENTRY_UNSUPPORTED with -- docs/ledger", rcGrep, outGrep, errGrep)
		}
	})

	// W3: detached linked worktree via --scope-dir.
	detDir := filepath.Join(t.TempDir(), "det")
	wtCmd := exec.Command("git", "-C", repo, "worktree", "add", "-q", "--detach", detDir, "HEAD")
	wtCmd.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
	if outBytes, err := wtCmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, outBytes)
	}
	defer func() {
		rm := exec.Command("git", "-C", repo, "worktree", "remove", "--force", detDir)
		rm.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
		_ = rm.Run()
	}()
	detEntry := filepath.Join(detDir, "docs", "ledger", "BL-4657.md")
	origBytes, err := os.ReadFile(detEntry)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(origBytes), "status: queued", "status: done", 1)
	if err := os.WriteFile(detEntry, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	exit, out, _ = runCLI("--scope-dir", detDir, "show", "BL-4657")
	if exit != 0 || !strings.Contains(out, `"status":"done"`) {
		t.Fatalf("detached worktree show exit=%d out=%s", exit, out)
	}
	exit, out, _ = runCLI("--scope-dir", repo, "show", "BL-4657")
	if exit != 0 || !strings.Contains(out, `"status":"queued"`) {
		t.Fatalf("main worktree show exit=%d out=%s", exit, out)
	}

	// W3 + W2: bad schema-2 configs return E_CONFIG_INVALID (and missing store.dir returns E_STORE_MISSING).
	cfgPath := filepath.Join(repo, ".aira", "config")
	origCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	restoreCfg := func() { _ = os.WriteFile(cfgPath, origCfg, 0o644) }
	defer restoreCfg()

	badTypeCfg := strings.Replace(string(origCfg), `"type": "enum"`, `"type": "text"`, 1)
	if err := os.WriteFile(cfgPath, []byte(badTypeCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	exit, out, _ = runCLI("--scope-dir", repo, "check", "--store")
	if exit != 2 || !strings.Contains(out, `"E_CONFIG_INVALID"`) || !strings.Contains(out, "store.classes[0].keys[0].type") {
		t.Fatalf("bad config type exit=%d out=%s", exit, out)
	}
	restoreCfg()

	missingDirCfg := strings.Replace(string(origCfg), `"dir": "docs/ledger"`, `"dir": ".aira/ledger"`, 1)
	if err := os.WriteFile(cfgPath, []byte(missingDirCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	exit, out, _ = runCLI("--scope-dir", repo, "check", "--store")
	if exit != 1 || !strings.Contains(out, `"E_STORE_MISSING"`) {
		t.Fatalf("missing store.dir exit=%d out=%s", exit, out)
	}
	restoreCfg()

	// R2: capitalized "Schema": 2 with project.prefixes: [] still reads E_CONFIG_INVALID on check --store.
	var doc map[string]any
	if err := json.Unmarshal(origCfg, &doc); err != nil {
		t.Fatal(err)
	}
	doc["Schema"] = doc["schema"]
	delete(doc, "schema")
	doc["project"].(map[string]any)["prefixes"] = []string{}
	upperSchema2Cfg, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, upperSchema2Cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	exit, out, _ = runCLI("--scope-dir", repo, "check", "--store")
	if exit != 2 || !strings.Contains(out, `"E_CONFIG_INVALID"`) {
		t.Fatalf("Schema:2 with project.prefixes:[] on check --store: exit=%d out=%s, want exit 2 E_CONFIG_INVALID", exit, out)
	}
	restoreCfg()

	// W9: no implied prefix leak across entry verbs (and W5 refs).
	for _, argv := range [][]string{
		{"--scope-dir", repo, "show", "BL-683"},
		{"--scope-dir", repo, "show", "FEE-BL-683"},
		{"--scope-dir", repo, "show", "FEE-BL-99999"},
		{"--scope-dir", repo, "list", "--all"},
		{"--scope-dir", repo, "check", "--store"},
		{"--scope-dir", repo, "refs", "FEE-BL-683"},
	} {
		_, o, e := runCLI(argv...)
		if strings.Contains(o, "FEE-") || strings.Contains(e, "FEE-") {
			t.Fatalf("W9 leak on %v: out=%s err=%s", argv, o, e)
		}
	}

	// W5 + A3-2: refs shape (no files/commits) + help refs naming git grep and git log + refs --help.
	exit, out, _ = runCLI("--scope-dir", repo, "refs", "BL-683")
	if exit != 0 {
		t.Fatalf("refs BL-683 exit=%d out=%s", exit, out)
	}
	var refsEnv struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &refsEnv); err != nil || !refsEnv.OK {
		t.Fatalf("refs BL-683 decode err=%v out=%s", err, out)
	}
	if _, hasFiles := refsEnv.Data["files"]; hasFiles {
		t.Fatalf("refs BL-683 unexpectedly returned files: %s", out)
	}
	if _, hasCommits := refsEnv.Data["commits"]; hasCommits {
		t.Fatalf("refs BL-683 unexpectedly returned commits: %s", out)
	}
	totalsMap, ok := refsEnv.Data["totals"].(map[string]any)
	if !ok || len(totalsMap) != 2 {
		t.Fatalf("refs BL-683 totals = %#v, want {entries, superseded_from}", refsEnv.Data["totals"])
	}
	exit, out, _ = runCLI("help", "refs")
	if exit != 0 || !strings.Contains(out, `"verb":"refs"`) || !strings.Contains(out, `"store":"entry-v1"`) ||
		!strings.Contains(out, "git grep") || !strings.Contains(out, "git log") {
		t.Fatalf("help refs exit=%d out=%s", exit, out)
	}
	exit, out, _ = runCLI("refs", "--help")
	if exit != 0 || !strings.Contains(out, `"verb":"refs"`) {
		t.Fatalf("refs --help exit=%d out=%s", exit, out)
	}

	// Verify no state.db or daemon.lock was created.
	if _, err := os.Stat(filepath.Join(privateState, "aira", "state.db")); !os.IsNotExist(err) {
		t.Fatal("state.db should not exist after stateless entry verbs")
	}
	if _, err := os.Stat(filepath.Join(privateState, "aira", "daemon.lock")); !os.IsNotExist(err) {
		t.Fatal("daemon.lock should not exist after stateless entry verbs")
	}
}
