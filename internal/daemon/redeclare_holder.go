package daemon

import (
	"fmt"
	"log"

	"aira/internal/runner"
)

// The holder check for a re-declare, in one file (AIRA-417). It is an accident guard,
// not a security boundary: see docs/security-model.md.
//
// covers: AIRA-417

// The result= token of the re-declare log line.
const (
	reDeclareRefused     = "refused"
	reDeclareReanchored  = "re-anchored"
	reDeclareEstablished = "established"
)

// isWorkerScopeID reports the kind of the lease keyed on scopeID: an aitest worker's
// (true) or a job's. The kind is a function of the key, so it is stored with the lease,
// survives a daemon restart, and nothing else in a frame can change it. A worker-shaped
// key enters the ledger only from worker-admit, which mints the id, or from a re-declare
// whose peer is inside the parent job: validateAdmitArgs refuses it from a plain admit.
func isWorkerScopeID(scopeID string) bool {
	name, _, _, _, ok := runner.ParseConfineScopeID(scopeID)
	return ok && runner.IsAitestWorkerScopeName(name)
}

// peerInParentJob reports whether pid runs inside the job scope that a worker lease
// belongs to. A worker id embeds the parent SUPERVISOR's pid while the process on the
// socket is the broker, a child of the suite, so the evidence is the broker's cgroup.
// claimedParent only says which scope to look for: it must be a job scope embedding the
// same supervisor pid, and the kernel must place the peer in it. The worker's own scope
// embeds that pid too, so a worker scope is never accepted as the parent.
//
// It reads /proc, so it runs before queue.mu is taken.
func (s *Server) peerInParentJob(pid int, workerScopeID, claimedParent string) bool {
	_, supervisor, _, _, ok := runner.ParseConfineScopeID(workerScopeID)
	_, parentPID, _, _, parentOK := runner.ParseConfineScopeID(claimedParent)
	if !ok || !parentOK || parentPID != supervisor || isWorkerScopeID(claimedParent) {
		return false
	}
	inScope := s.peerInScope
	if inScope == nil {
		inScope = runner.PIDInConfineScope
	}
	return inScope(pid, claimedParent)
}

// reDeclareRefusal returns why request's peer may not take the lease, or "". existing is
// the live granted lease, nil when the ledger has none (after a daemon restart).
// queue.mu must be held.
func reDeclareRefusal(existing *admitWaiter, request admitRequest) string {
	if !request.peerSameUID || request.clientPID <= 0 || request.processStartTick == 0 {
		return "the peer is not an identified process of this user"
	}
	if existing != nil {
		if request.clientPID != existing.clientPID || request.processStartTick != existing.processStartTick {
			return fmt.Sprintf("the lease is held by pid %d (start tick %d)", existing.clientPID, existing.processStartTick)
		}
		return ""
	}
	_, supervisor, _, _, ok := runner.ParseConfineScopeID(request.scopeID)
	switch {
	case !ok:
		return "the scope id names no holder"
	case isWorkerScopeID(request.scopeID):
		if !request.peerInParentJob {
			return fmt.Sprintf("the peer is not inside the job scope of supervisor pid %d (claimed parent %q)", supervisor, request.parentScopeID)
		}
	case request.clientPID != supervisor:
		return fmt.Sprintf("the scope belongs to supervisor pid %d", supervisor)
	}
	return ""
}

// logReDeclare writes the one line every re-anchor decision leaves.
func logReDeclare(result, code string, request admitRequest, err error) {
	if code == "" {
		code = "OK"
	}
	kind, detail := "job", ""
	if isWorkerScopeID(request.scopeID) {
		kind = "worker"
	}
	if err != nil {
		detail = ": " + err.Error()
	}
	log.Printf("aira daemon: re-declare: result=%s code=%s scope=%q kind=%s peer-pid=%d peer-start=%d%s",
		result, code, request.scopeID, kind, request.clientPID, request.processStartTick, detail)
}
