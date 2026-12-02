//go:build linux

package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	workerAdmitBrokerProtocolVersion = 1
	workerAdmitBrokerMinBytes        = int64(1 << 20)
	workerAdmitBrokerMaxBytes        = int64(1 << 50)
	workerAdmitBrokerMaxLineBytes    = 1 << 20
)

// WorkerAdmitBrokerConfig holds default coordinates for RunWorkerAdmitBroker.
// Individual NDJSON probe/claim requests may supply or override JobID,
// OuterScope, ParentScopeID, and Signature per request.
type WorkerAdmitBrokerConfig struct {
	SocketPath    string
	JobID         string
	OuterScope    string
	ParentScopeID string
	Signature     string

	// requestFn overrides RequestWorkerAdmit in unit tests.
	requestFn func(context.Context, WorkerAdmitClientRequest) WorkerAdmitOutcome
}

type workerAdmitBrokerRequest struct {
	ID             string `json:"id"`
	Op             string `json:"op"`
	JobID          string `json:"job_id,omitempty"`
	OuterScope     string `json:"outer_scope,omitempty"`
	ParentScopeID  string `json:"parent_scope_id,omitempty"`
	Signature      string `json:"signature,omitempty"`
	EstimatedBytes int64  `json:"estimated_bytes,omitempty"`
	EstimatedCPU   int64  `json:"estimated_cpu,omitempty"`
	MaxWaitMS      int64  `json:"max_wait_ms,omitempty"`
	LeaseID        string `json:"lease_id,omitempty"`
	WorkerID       string `json:"worker_id,omitempty"`
	TargetID       string `json:"target_id,omitempty"`
}

type workerAdmitBrokerResponse struct {
	ID             string `json:"id,omitempty"`
	Op             string `json:"op"`
	Version        int    `json:"version,omitempty"`
	OK             *bool  `json:"ok,omitempty"`
	Released       *bool  `json:"released,omitempty"`
	Cancelled      *bool  `json:"cancelled,omitempty"`
	TargetID       string `json:"target_id,omitempty"`
	LeaseID        string `json:"lease_id,omitempty"`
	State          string `json:"state,omitempty"`
	Class          string `json:"class,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Detail         string `json:"detail,omitempty"`
	WorkerID       string `json:"worker_id,omitempty"`
	ScopePath      string `json:"scope_path,omitempty"`
	MemoryMax      int64  `json:"memory_max,omitempty"`
	Containment    string `json:"containment,omitempty"`
	Reserved       int64  `json:"reserved,omitempty"`
	SwapCap        string `json:"swap_cap,omitempty"`
	ParentScopeID  string `json:"parent_scope_id,omitempty"`
	AvailableBytes *int64 `json:"available_bytes,omitempty"`
	AvailableCPU   *int64 `json:"available_cpu,omitempty"`
}

type brokerInflightEntry struct {
	token  uint64
	cancel context.CancelFunc
}

type workerAdmitBroker struct {
	cfg       WorkerAdmitBrokerConfig
	requestFn func(context.Context, WorkerAdmitClientRequest) WorkerAdmitOutcome
	ctx       context.Context
	cancel    context.CancelFunc
	stdout    io.Writer
	writeMu   sync.Mutex

	mu       sync.Mutex
	closed   bool
	leases   map[string]*WorkerAdmitLease
	inflight map[string]brokerInflightEntry
	seq      atomic.Uint64
	wg       sync.WaitGroup
}

// RunWorkerAdmitBroker runs ONE multiplexed worker-admit broker speaking NDJSON
// on stdin/stdout for an aitest supervisor. It emits {"op":"ready","version":1}
// on startup, serves concurrent probe/claim/release/cancel/shutdown commands,
// holds every granted *WorkerAdmitLease (with its leaseKeeper ARDR reconnect
// loop) until release/shutdown, and releases all held leases immediately on
// stdin EOF or context cancellation.
func RunWorkerAdmitBroker(ctx context.Context, cfg WorkerAdmitBrokerConfig, stdin io.Reader, stdout io.Writer) error {
	reqFn := cfg.requestFn
	if reqFn == nil {
		reqFn = RequestWorkerAdmit
	}
	brokerCtx, brokerCancel := context.WithCancel(ctx)
	b := &workerAdmitBroker{
		cfg:       cfg,
		requestFn: reqFn,
		ctx:       brokerCtx,
		cancel:    brokerCancel,
		stdout:    stdout,
		leases:    make(map[string]*WorkerAdmitLease),
		inflight:  make(map[string]brokerInflightEntry),
	}

	// Emit startup handshake before blocking on stdin so aitest can verify
	// broker support immediately.
	if err := b.emit(workerAdmitBrokerResponse{Op: "ready", Version: workerAdmitBrokerProtocolVersion}); err != nil {
		brokerCancel()
		return err
	}

	defer func() {
		b.closeAll()
		b.wg.Wait()
	}()

	linesCh := make(chan string)
	scanErrCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 4096), workerAdmitBrokerMaxLineBytes)
		for scanner.Scan() {
			select {
			case linesCh <- scanner.Text():
			case <-brokerCtx.Done():
				return
			}
		}
		scanErrCh <- scanner.Err()
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-scanErrCh:
			return err
		case rawLine := <-linesCh:
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			var req workerAdmitBrokerRequest
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				_ = b.emit(brokerInvalidArg("", "", WorkerAdmitReasonArgumentsInvalid, fmt.Sprintf("invalid json request: %v", err)))
				continue
			}
			switch req.Op {
			case "probe", "claim":
				b.handleAdmit(req)
			case "release":
				b.handleRelease(req)
			case "cancel":
				b.handleCancel(req)
			case "shutdown":
				b.closeAll()
				b.wg.Wait()
				ok := true
				_ = b.emit(workerAdmitBrokerResponse{ID: req.ID, Op: "shutdown", OK: &ok})
				return nil
			default:
				_ = b.emit(brokerInvalidArg(req.ID, req.Op, WorkerAdmitReasonArgumentsInvalid, fmt.Sprintf("unknown op %q", req.Op)))
			}
		}
	}
}

func (b *workerAdmitBroker) handleAdmit(req workerAdmitBrokerRequest) {
	probe := req.Op == "probe"
	jobID := firstNonEmpty(req.JobID, b.cfg.JobID)
	outerScope := firstNonEmpty(req.OuterScope, b.cfg.OuterScope)
	parentScopeID := firstNonEmpty(req.ParentScopeID, b.cfg.ParentScopeID)
	signature := firstNonEmpty(req.Signature, b.cfg.Signature)

	if jobID == "" || outerScope == "" || parentScopeID == "" {
		_ = b.emit(brokerInvalidArg(req.ID, req.Op, WorkerAdmitReasonArgumentsInvalid, "job_id, outer_scope, and parent_scope_id are required"))
		return
	}
	estimatedBytes := req.EstimatedBytes
	if probe && estimatedBytes == 0 {
		estimatedBytes = workerAdmitBrokerMinBytes
	}
	if estimatedBytes < workerAdmitBrokerMinBytes || estimatedBytes > workerAdmitBrokerMaxBytes {
		_ = b.emit(brokerInvalidArg(req.ID, req.Op, WorkerAdmitReasonEstimatedBytesOutOfRange, "estimated_bytes must be between 1MiB and 1PiB"))
		return
	}
	estimatedCPU := req.EstimatedCPU
	if estimatedCPU == 0 {
		estimatedCPU = DefaultConfineCPUCores
	}
	if estimatedCPU < 1 {
		_ = b.emit(brokerInvalidArg(req.ID, req.Op, WorkerAdmitReasonArgumentsInvalid, "estimated_cpu must be positive"))
		return
	}
	if req.MaxWaitMS < 0 {
		_ = b.emit(brokerInvalidArg(req.ID, req.Op, WorkerAdmitReasonMaxWaitInvalid, "max_wait_ms must be non-negative"))
		return
	}

	var (
		opCtx    context.Context
		opCancel context.CancelFunc
	)
	if !probe && req.MaxWaitMS > 0 {
		opCtx, opCancel = context.WithTimeout(b.ctx, time.Duration(req.MaxWaitMS)*time.Millisecond)
	} else {
		opCtx, opCancel = context.WithCancel(b.ctx)
	}

	token := b.seq.Add(1)
	inflightKey := req.ID
	if inflightKey == "" {
		inflightKey = "anon-" + strconv.FormatUint(token, 10)
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		opCancel()
		return
	}
	b.inflight[inflightKey] = brokerInflightEntry{token: token, cancel: opCancel}
	b.wg.Add(1)
	b.mu.Unlock()

	clientReq := WorkerAdmitClientRequest{
		SocketPath:     b.cfg.SocketPath,
		JobID:          jobID,
		OuterScope:     outerScope,
		ParentScopeID:  parentScopeID,
		Signature:      signature,
		EstimatedBytes: estimatedBytes,
		EstimatedCPU:   estimatedCPU,
	}
	if !probe {
		clientReq.MaxWait = DefaultConfineReserveMaxWait
	}

	go func() {
		defer b.wg.Done()
		defer func() {
			opCancel()
			b.mu.Lock()
			if cur, ok := b.inflight[inflightKey]; ok && cur.token == token {
				delete(b.inflight, inflightKey)
			}
			b.mu.Unlock()
		}()

		outcome := b.requestFn(opCtx, clientReq)

		if outcome.Granted() && outcome.Lease != nil {
			b.mu.Lock()
			if b.closed {
				b.mu.Unlock()
				_ = outcome.Lease.Close()
				return
			}
			leaseID := b.allocateLeaseIDLocked(req.ID, outcome.Lease.WorkerID)
			b.leases[leaseID] = outcome.Lease
			b.mu.Unlock()

			parent := outcome.Lease.ParentScopeID
			if parent == "" {
				parent = parentScopeID
			}
			_ = b.emit(workerAdmitBrokerResponse{
				ID:            req.ID,
				Op:            req.Op,
				LeaseID:       leaseID,
				State:         outcome.State,
				Class:         outcome.Class,
				Reason:        outcome.Reason,
				Detail:        outcome.Detail,
				WorkerID:      outcome.Lease.WorkerID,
				ScopePath:     outcome.Lease.ScopePath,
				MemoryMax:     outcome.Lease.MemoryMax,
				Containment:   outcome.Lease.Containment,
				Reserved:      outcome.Lease.Reserved,
				SwapCap:       outcome.Lease.SwapCap,
				ParentScopeID: parent,
			})
			return
		}

		if b.isClosed() {
			return
		}

		resp := workerAdmitBrokerResponse{
			ID:     req.ID,
			Op:     req.Op,
			State:  outcome.State,
			Class:  outcome.Class,
			Reason: outcome.Reason,
			Detail: outcome.Detail,
		}
		if err := opCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				resp.State = WorkerAdmitStateTimeout
				resp.Class = WorkerAdmitClassContended
				resp.Reason = WorkerAdmitReasonResponseTimeout
				resp.Detail = "claim timed out after max_wait_ms"
			} else if errors.Is(err, context.Canceled) {
				resp.State = WorkerAdmitStateDenied
				resp.Class = WorkerAdmitClassContended
				resp.Reason = "cancelled"
				resp.Detail = "request cancelled"
			}
		} else if outcome.State == WorkerAdmitStateDenied && outcome.Reason == WorkerAdmitReasonSnapshot {
			availBytes := outcome.AvailableBytes
			availCPU := outcome.AvailableCPU
			resp.AvailableBytes = &availBytes
			resp.AvailableCPU = &availCPU
		}
		_ = b.emit(resp)
	}()
}

func (b *workerAdmitBroker) allocateLeaseIDLocked(reqID, workerID string) string {
	if reqID != "" {
		if _, used := b.leases[reqID]; !used {
			return reqID
		}
	}
	if workerID != "" {
		if _, used := b.leases[workerID]; !used {
			return workerID
		}
	}
	for {
		candidate := "lease-" + strconv.FormatUint(b.seq.Add(1), 10)
		if _, used := b.leases[candidate]; !used {
			return candidate
		}
	}
}

func (b *workerAdmitBroker) handleRelease(req workerAdmitBrokerRequest) {
	leaseID := req.LeaseID
	var lease *WorkerAdmitLease

	b.mu.Lock()
	if leaseID != "" {
		if found, ok := b.leases[leaseID]; ok {
			lease = found
			delete(b.leases, leaseID)
		}
	} else if req.WorkerID != "" {
		for id, candidate := range b.leases {
			if candidate.WorkerID == req.WorkerID {
				leaseID = id
				lease = candidate
				delete(b.leases, id)
				break
			}
		}
	}
	b.mu.Unlock()

	released := false
	if lease != nil {
		_ = lease.Close()
		released = true
	}
	ok := true
	_ = b.emit(workerAdmitBrokerResponse{
		ID:       req.ID,
		Op:       "release",
		OK:       &ok,
		Released: &released,
		LeaseID:  leaseID,
	})
}

func (b *workerAdmitBroker) handleCancel(req workerAdmitBrokerRequest) {
	var cancelFn context.CancelFunc
	b.mu.Lock()
	if entry, ok := b.inflight[req.TargetID]; ok {
		cancelFn = entry.cancel
	}
	b.mu.Unlock()

	cancelled := false
	if cancelFn != nil {
		cancelFn()
		cancelled = true
	}
	ok := true
	_ = b.emit(workerAdmitBrokerResponse{
		ID:        req.ID,
		Op:        "cancel",
		OK:        &ok,
		Cancelled: &cancelled,
		TargetID:  req.TargetID,
	})
}

func (b *workerAdmitBroker) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func (b *workerAdmitBroker) closeAll() {
	b.mu.Lock()
	b.closed = true
	inflight := make([]context.CancelFunc, 0, len(b.inflight))
	for key, entry := range b.inflight {
		inflight = append(inflight, entry.cancel)
		delete(b.inflight, key)
	}
	leases := make([]*WorkerAdmitLease, 0, len(b.leases))
	for key, lease := range b.leases {
		leases = append(leases, lease)
		delete(b.leases, key)
	}
	b.mu.Unlock()

	b.cancel()
	for _, cancelFn := range inflight {
		cancelFn()
	}
	for _, lease := range leases {
		_ = lease.Close()
	}
}

func (b *workerAdmitBroker) emit(resp workerAdmitBrokerResponse) error {
	payload, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	_, err = b.stdout.Write(payload)
	return err
}

func brokerInvalidArg(id, op, reason, detail string) workerAdmitBrokerResponse {
	return workerAdmitBrokerResponse{
		ID:     id,
		Op:     op,
		State:  WorkerAdmitStateArgumentInvalid,
		Class:  WorkerAdmitClassRequestInvalid,
		Reason: reason,
		Detail: detail,
	}
}

func firstNonEmpty(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}
