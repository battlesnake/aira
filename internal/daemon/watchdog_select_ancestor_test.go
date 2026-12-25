package daemon

import "testing"

func TestSelectOffenderEveryPredicateGates(t *testing.T) {
	base := eligibleTree()
	if got, _ := selectOffender(base, 100, 999, "/user.slice/aira.service"); got == nil || got.pid != 20 {
		t.Fatalf("got=%+v", got)
	}
	mutations := []struct {
		name   string
		mutate func(map[int]watchdogProc)
	}{
		{"finite ancestor", func(p map[int]watchdogProc) {
			q := p[20]
			q.cgroup.uncapped = false
			p[20] = q
			q = p[21]
			q.rss = 0
			p[21] = q
		}},
		{"non agent", func(p map[int]watchdogProc) { delete(p, 10) }},
		{"light", func(p map[int]watchdogProc) {
			q := p[20]
			q.rss = 99
			p[20] = q
			q = p[21]
			q.rss = 99
			p[21] = q
		}},
		{"protected", func(p map[int]watchdogProc) {
			q := p[20]
			q.cgroup.path = "/system.slice/db.service"
			p[20] = q
			q = p[21]
			q.rss = 0
			p[21] = q
		}},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			p := eligibleTree()
			tc.mutate(p)
			if got, _ := selectOffender(p, 100, 999, "/user.slice/aira.service"); got != nil {
				t.Fatalf("selected %+v", got)
			}
		})
	}
}

// verifies: AIRA-16 (first half), AIRA-419 — an uncapped scope that AIRA named is
// a target like any other, except inside aira.slice, where nothing ever is.
func TestSelectOffenderTargetsUncappedAIRAScopeAndSpares(t *testing.T) {
	airaTree := func(slice string, uncapped bool) map[int]watchdogProc {
		p := eligibleTree()
		for _, pid := range []int{20, 21} {
			q := p[pid]
			q.cgroup = watchdogCgroup{path: "/" + slice + "/.aira-CONFINE-job.scope", uncapped: uncapped}
			p[pid] = q
		}
		return p
	}
	if got, _ := selectOffender(airaTree("user.slice", true), 100, 999, "/user.slice/aira.service"); got == nil || got.pid != 20 {
		t.Fatalf("genuinely uncapped .aira- scope must be selectable: got=%+v", got)
	}
	if got, _ := selectOffender(airaTree("user.slice", false), 100, 999, "/user.slice/aira.service"); got != nil {
		t.Fatalf("capped .aira- scope must stay exempt: selected %+v", got)
	}
	if got, _ := selectOffender(airaTree("aira.slice", true), 100, 999, "/user.slice/aira.service"); got != nil {
		t.Fatalf("nothing in aira.slice may be selected: %+v", got)
	}
}

func TestSelectOffenderBiggestRSSWithPIDAscendingTieBreakAndCriticalProtection(t *testing.T) {
	p := eligibleTree()
	for _, pid := range []int{30, 19} {
		p[pid] = watchdogProc{pid: pid, ppid: 10, comm: "worker", rss: 700, startTime: uint64(pid), cgroup: watchdogCgroup{path: "/user.slice/session.scope", uncapped: true}}
	}
	selected, _ := selectOffender(p, 100, 999, "/user.slice/aira.service")
	if selected == nil || selected.pid != 19 {
		t.Fatalf("selected=%+v want pid 19", selected)
	}
	for _, proc := range []watchdogProc{
		{pid: 1, ppid: 10, comm: "worker", rss: 900, startTime: 1, cgroup: watchdogCgroup{path: "/user.slice/session.scope", uncapped: true}},
		{pid: 999, ppid: 10, comm: "worker", rss: 900, startTime: 999, cgroup: watchdogCgroup{path: "/user.slice/session.scope", uncapped: true}},
		{pid: 31, ppid: 10, comm: "worker", rss: 900, startTime: 31, cgroup: watchdogCgroup{path: "/user.slice/aira.service", uncapped: true}},
	} {
		p := eligibleTree()
		p[proc.pid] = proc
		selected, _ := selectOffender(p, 100, 999, "/user.slice/aira.service")
		if selected == nil || selected.pid != 20 {
			t.Fatalf("critical candidate %+v displaced safe selection: %+v", proc, selected)
		}
	}
}
