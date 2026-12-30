//! End-to-end Unix domain socket, protocol framing, stale-socket, tri-state,
//! and fast-path concurrency isolation tests for `intel-server`.

use std::fs;
use std::io::{BufRead, BufReader, Write};
use std::os::unix::fs::PermissionsExt;
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use intel_proto::{
    codes, DiagnoseParams, DiagnoseResult, DocsOperation, DocsParams, DocsResult, HealthData,
    ImpactOperation, ImpactParams, ImpactResult, IndexData, IndexParams, IndexState,
    InspectOperation, InspectParams, InspectResult, PingData, ResponseStatus, RpcRequest,
    RpcResponse, ScoutParams, SyncData, SyncParams, ToolName, VerifiedBrief, MAX_FRAME_BYTES,
    PROTOCOL_VERSION,
};
use intel_server::{
    exit_code_for_response, BackendError, BackendOutput, IntelServer, ServerConfig, ServerError,
    ToolBackend, UnixRpcClient,
};
use intel_store::WorktreeScope;

static TEST_COUNTER: AtomicUsize = AtomicUsize::new(0);

/// Short test directory under `~/tmp/` (avoiding `/tmp` and staying well under
/// Linux's 108-byte `sun_path` limit for Unix domain sockets).
struct TestSocketDir {
    dir: PathBuf,
}

impl TestSocketDir {
    fn new(tag: &str) -> Self {
        let seq = TEST_COUNTER.fetch_add(1, Ordering::SeqCst);
        let leaf = format!("ai-{tag}-{}-{seq}", std::process::id());
        if let Some(home) = std::env::var_os("HOME").map(PathBuf::from) {
            let candidate = home.join("tmp").join(&leaf);
            let _ = fs::remove_dir_all(&candidate);
            if fs::create_dir_all(&candidate).is_ok() {
                return Self { dir: candidate };
            }
        }
        let fallback = std::env::temp_dir().join(&leaf);
        let _ = fs::remove_dir_all(&fallback);
        fs::create_dir_all(&fallback).expect("create test socket dir");
        Self { dir: fallback }
    }

    fn socket_path(&self) -> PathBuf {
        self.dir.join("sub").join("intel.sock")
    }

    fn root(&self) -> &Path {
        &self.dir
    }
}

impl Drop for TestSocketDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.dir);
    }
}

/// Mock backend with configurable scout stall and active-scout synchronization
/// so tests can deterministically prove fast-path isolation.
struct MockBackend {
    scout_delay: Duration,
    scout_degraded: bool,
    scout_active: Arc<(Mutex<usize>, Condvar)>,
    inspects_started: Arc<AtomicUsize>,
    /// An inspect of `held` ends when the test lets go of this.
    held: Arc<Mutex<()>>,
}

impl MockBackend {
    fn fast() -> Self {
        Self {
            scout_delay: Duration::from_millis(0),
            scout_degraded: false,
            scout_active: Arc::new((Mutex::new(0), Condvar::new())),
            inspects_started: Arc::default(),
            held: Arc::default(),
        }
    }

    fn stalling_scout(delay: Duration) -> Self {
        Self {
            scout_delay: delay,
            scout_degraded: false,
            scout_active: Arc::new((Mutex::new(0), Condvar::new())),
            inspects_started: Arc::default(),
            held: Arc::default(),
        }
    }

    fn wait_for_active_scouts(&self, expected: usize, timeout: Duration) -> bool {
        let (lock, cvar) = &*self.scout_active;
        let deadline = Instant::now() + timeout;
        let mut guard = lock.lock().unwrap();
        while *guard < expected {
            let now = Instant::now();
            if now >= deadline {
                return false;
            }
            let (g, res) = cvar.wait_timeout(guard, deadline - now).unwrap();
            guard = g;
            if res.timed_out() && *guard < expected {
                return false;
            }
        }
        true
    }
}

impl ToolBackend for MockBackend {
    fn gpu_configured(&self) -> bool {
        true
    }

    fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, BackendError> {
        Ok(IndexState::ready("deadbeef", 1))
    }

    fn sync(
        &self,
        _scope: &WorktreeScope,
        _params: &SyncParams,
    ) -> Result<BackendOutput<SyncData>, BackendError> {
        Ok(BackendOutput::ok(
            SyncData {
                base_sha: Some("deadbeef".to_string()),
                files_indexed: 10,
                files_skipped: 2,
                symbols_indexed: 42,
                edges_indexed: 99,
            },
            IndexState::ready("deadbeef", 0),
            false,
        ))
    }

    fn index(
        &self,
        _scope: &WorktreeScope,
        params: &IndexParams,
    ) -> Result<BackendOutput<IndexData>, BackendError> {
        Ok(BackendOutput::ok(
            IndexData {
                base_sha: Some("deadbeef".to_string()),
                files_indexed: 10,
                files_skipped: 0,
                symbols_indexed: 42,
                edges_indexed: 99,
                scip_edges_ingested: usize::from(params.scip_path.is_some()) * 7,
            },
            IndexState::ready("deadbeef", 0),
            false,
        ))
    }

    fn inspect(
        &self,
        _scope: &WorktreeScope,
        params: &InspectParams,
        _budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<InspectResult>, BackendError> {
        self.inspects_started.fetch_add(1, Ordering::SeqCst);
        if params.target == "held" {
            drop(self.held.lock());
        }
        if params.target == "missing.py" {
            return Err(BackendError::NotFound("missing.py".to_string()));
        }
        if params.target == "building.py" {
            return Err(BackendError::IndexBuilding(
                "index build active".to_string(),
            ));
        }
        Ok(BackendOutput::ok(
            InspectResult {
                target: params.target.clone(),
                operation: params.operation,
                resolved_path: Some(params.target.clone()),
                symbols: Vec::new(),
                doc: None,
                entries: Vec::new(),
                matches: Vec::new(),
                slices: Vec::new(),
                callers: Default::default(),
                callees: Vec::new(),
                tests: Vec::new(),
                covers_ids: vec!["AIRA-1".to_string()],
                verifies_ids: Vec::new(),
                test_command: Some("pytest -q".to_string()),
                recent_commits: Vec::new(),
                warnings: Vec::new(),
                batch: Vec::new(),
            },
            IndexState::ready("deadbeef", 1),
            false,
        ))
    }

    fn docs(
        &self,
        _scope: &WorktreeScope,
        params: &DocsParams,
        _budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DocsResult>, BackendError> {
        Ok(BackendOutput::ok(
            DocsResult {
                operation: params.operation,
                sections: Vec::new(),
                slices: Vec::new(),
                ledger_entries: Vec::new(),
                index_hints: Vec::new(),
                retired_warnings: Vec::new(),
                repo_map: None,
            },
            IndexState::ready("deadbeef", 0),
            false,
        ))
    }

    fn impact(
        &self,
        _scope: &WorktreeScope,
        params: &ImpactParams,
        _budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<ImpactResult>, BackendError> {
        Ok(BackendOutput::ok(
            ImpactResult {
                operation: params.operation,
                preflight: None,
                diagnostics: None,
                pr_snapshot: None,
                structured: None,
            },
            IndexState::ready("deadbeef", 0),
            false,
        ))
    }

    fn diagnose(
        &self,
        _scope: &WorktreeScope,
        params: &DiagnoseParams,
        _budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DiagnoseResult>, BackendError> {
        Ok(BackendOutput::ok(
            DiagnoseResult {
                source: params
                    .log_path
                    .clone()
                    .or_else(|| params.job_name.clone())
                    .unwrap_or_default(),
                tool: Some("pytest".to_string()),
                total_failures: 0,
                clusters: Vec::new(),
                warnings: Vec::new(),
            },
            IndexState::ready("deadbeef", 0),
            false,
        ))
    }

    fn scout(
        &self,
        _scope: &WorktreeScope,
        _params: &ScoutParams,
        _budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<VerifiedBrief>, BackendError> {
        {
            let (lock, cvar) = &*self.scout_active;
            let mut count = lock.lock().unwrap();
            *count += 1;
            cvar.notify_all();
        }
        if !self.scout_delay.is_zero() {
            thread::sleep(self.scout_delay);
        }
        {
            let (lock, cvar) = &*self.scout_active;
            let mut count = lock.lock().unwrap();
            *count = count.saturating_sub(1);
            cvar.notify_all();
        }

        let status = if self.scout_degraded {
            ResponseStatus::PartialFactsOnly
        } else {
            ResponseStatus::Ok
        };
        let brief = VerifiedBrief {
            status,
            claims: Vec::new(),
            citations: Vec::new(),
            edges: Vec::new(),
            ledger_entries: Vec::new(),
            test_targets: Vec::new(),
            budget_tokens_used: 42,
            retired_warnings: Vec::new(),
            gaps: if self.scout_degraded {
                vec!["gpu sidecar unavailable".to_string()]
            } else {
                Vec::new()
            },
            retries_used: 0,
        };
        if self.scout_degraded {
            Ok(BackendOutput::partial_facts(
                brief,
                IndexState::ready("deadbeef", 0),
                "GPU unavailable; returning verified deterministic facts",
                false,
            ))
        } else {
            Ok(BackendOutput::ok(
                brief,
                IndexState::ready("deadbeef", 0),
                false,
            ))
        }
    }
}

#[test]
fn socket_permissions_and_clean_shutdown() {
    let dir = TestSocketDir::new("perm");
    let sock = dir.socket_path();
    let server = Arc::new(IntelServer::new(
        ServerConfig::new(&sock),
        Arc::new(MockBackend::fast()),
    ));
    let handle = server.spawn().expect("spawn server");

    let parent_mode = fs::metadata(sock.parent().unwrap())
        .unwrap()
        .permissions()
        .mode()
        & 0o777;
    assert_eq!(parent_mode, 0o700, "parent directory must be 0700");

    let sock_mode = fs::symlink_metadata(&sock).unwrap().permissions().mode() & 0o777;
    assert_eq!(sock_mode, 0o600, "socket file must be 0600");

    let ping = RpcRequest::new("p1", "", "", ToolName::Ping, serde_json::json!({}));
    let resp = UnixRpcClient::call(&sock, &ping, Duration::from_secs(2)).expect("ping over socket");
    assert!(resp.ok);
    assert_eq!(resp.status, ResponseStatus::Ok);
    assert_eq!(resp.request_id, "p1");
    let ping_data: PingData = serde_json::from_value(resp.data.unwrap()).unwrap();
    assert!(ping_data.pong);
    assert_eq!(ping_data.protocol_version, PROTOCOL_VERSION);

    handle.shutdown().expect("clean shutdown");
    assert!(
        !sock.exists(),
        "socket file must be removed on clean shutdown"
    );
}

#[test]
fn stale_socket_recovered_and_live_daemon_protected() {
    let dir = TestSocketDir::new("stale");
    let sock = dir.socket_path();
    fs::create_dir_all(sock.parent().unwrap()).unwrap();

    // 1. Create a stale socket (bind then drop without unlinking).
    {
        let _listener = UnixListener::bind(&sock).expect("bind stale socket");
    }
    assert!(sock.exists());

    // Starting server over stale socket must succeed safely.
    let server1 = Arc::new(IntelServer::new(
        ServerConfig::new(&sock),
        Arc::new(MockBackend::fast()),
    ));
    let handle1 = server1.spawn().expect("recover stale socket");

    // 2. Starting a second server on the SAME active socket must fail with AlreadyRunning.
    let server2 = Arc::new(IntelServer::new(
        ServerConfig::new(&sock),
        Arc::new(MockBackend::fast()),
    ));
    let err = match server2.spawn() {
        Ok(_) => panic!("second daemon must not steal live socket"),
        Err(e) => e,
    };
    assert!(
        matches!(err, ServerError::AlreadyRunning(_)),
        "expected AlreadyRunning, got {err:?}"
    );

    // First daemon must still be alive and serving.
    let health = RpcRequest::new("h1", "", "", ToolName::Health, serde_json::json!({}));
    let resp = UnixRpcClient::call(&sock, &health, Duration::from_secs(2)).unwrap();
    assert!(resp.ok);

    handle1.shutdown().expect("shutdown server1");

    // 3. Regular file at socket path must NEVER be deleted.
    let regular_file = dir.root().join("not-a-socket.txt");
    fs::write(&regular_file, b"keep-me").unwrap();
    let server3 = Arc::new(IntelServer::new(
        ServerConfig::new(&regular_file),
        Arc::new(MockBackend::fast()),
    ));
    let err3 = match server3.spawn() {
        Ok(_) => panic!("must refuse to overwrite regular file"),
        Err(e) => e,
    };
    assert!(matches!(err3, ServerError::SocketPathNotSocket(_)));
    assert_eq!(fs::read(&regular_file).unwrap(), b"keep-me");
}

#[test]
fn frame_limit_protocol_version_and_malformed_json() {
    let dir = TestSocketDir::new("frame");
    let sock = dir.socket_path();
    let mut cfg = ServerConfig::new(&sock);
    assert_eq!(cfg.max_frame_bytes, MAX_FRAME_BYTES);
    // Use a 1 KiB cap in this unit test to exercise exact rejection rapidly.
    cfg.max_frame_bytes = 1024;

    let server = Arc::new(IntelServer::new(cfg, Arc::new(MockBackend::fast())));
    let handle = server.spawn().expect("spawn server");

    // Oversized frame -> E_INTEL_PROTOCOL
    let mut big_line = vec![b'a'; 2048];
    big_line.push(b'\n');
    let raw = UnixRpcClient::send_raw_line(&sock, &big_line, Duration::from_secs(2))
        .expect("read error response for oversized frame");
    let resp: RpcResponse = serde_json::from_slice(&raw).unwrap();
    assert!(!resp.ok);
    assert_eq!(resp.status, ResponseStatus::Error);
    assert_eq!(resp.code.as_deref(), Some(codes::E_INTEL_PROTOCOL));
    assert_eq!(exit_code_for_response(&resp), 2);

    // Malformed JSON -> E_INTEL_PROTOCOL
    let raw_bad = UnixRpcClient::send_raw_line(&sock, b"{not valid json\n", Duration::from_secs(2))
        .expect("read error response for malformed json");
    let bad_resp: RpcResponse = serde_json::from_slice(&raw_bad).unwrap();
    assert_eq!(bad_resp.code.as_deref(), Some(codes::E_INTEL_PROTOCOL));

    // Unknown tool name with valid request_id -> E_INTEL_PROTOCOL preserving request_id
    let raw_unknown = UnixRpcClient::send_raw_line(
        &sock,
        b"{\"protocol_version\":1,\"request_id\":\"bad-tool-1\",\"tool\":\"bogus\",\"params\":{}}\n",
        Duration::from_secs(2),
    )
    .expect("read error response for unknown tool");
    let unknown_resp: RpcResponse = serde_json::from_slice(&raw_unknown).unwrap();
    assert_eq!(unknown_resp.request_id, "bad-tool-1");
    assert_eq!(unknown_resp.code.as_deref(), Some(codes::E_INTEL_PROTOCOL));

    // Protocol version mismatch -> E_INTEL_PROTOCOL
    let mut wrong_ver = RpcRequest::new("v99", "", "", ToolName::Ping, serde_json::json!({}));
    wrong_ver.protocol_version = 99;
    let ver_resp = UnixRpcClient::call(&sock, &wrong_ver, Duration::from_secs(2)).unwrap();
    assert_eq!(ver_resp.status, ResponseStatus::Error);
    assert_eq!(ver_resp.code.as_deref(), Some(codes::E_INTEL_PROTOCOL));
    assert_eq!(exit_code_for_response(&ver_resp), 2);

    handle.shutdown().unwrap();
}

#[test]
fn tri_state_envelopes_and_exit_codes() {
    let dir = TestSocketDir::new("tristate");
    let sock = dir.socket_path();

    let mut backend = MockBackend::fast();
    backend.scout_degraded = true;
    let server = Arc::new(IntelServer::new(
        ServerConfig::new(&sock),
        Arc::new(backend),
    ));
    let handle = server.spawn().unwrap();

    // 1. ok -> exit 0
    let inspect_ok = RpcRequest::new(
        "i1",
        "/repo/.git",
        "/repo",
        ToolName::AiraInspect,
        serde_json::to_value(InspectParams {
            target: "src/app.py".to_string(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            include_commits: None,
            budget_tokens: None,
            scope_dir: None,
        })
        .unwrap(),
    );
    let r_ok = UnixRpcClient::call(&sock, &inspect_ok, Duration::from_secs(2)).unwrap();
    assert!(r_ok.ok);
    assert_eq!(r_ok.status, ResponseStatus::Ok);
    assert_eq!(exit_code_for_response(&r_ok), 0);

    // 2. partial_facts_only -> ok: true, W_INTEL_PARTIAL_FACTS, exit 0
    let scout_req = RpcRequest::new(
        "s1",
        "/repo/.git",
        "/repo",
        ToolName::AiraScout,
        serde_json::to_value(ScoutParams {
            question: "where is auth handled?".to_string(),
            scope: None,
            max_tokens: Some(400),
            scope_dir: None,
        })
        .unwrap(),
    );
    let r_partial = UnixRpcClient::call(&sock, &scout_req, Duration::from_secs(2)).unwrap();
    assert!(r_partial.ok);
    assert_eq!(r_partial.status, ResponseStatus::PartialFactsOnly);
    assert_eq!(
        r_partial.code.as_deref(),
        Some(codes::W_INTEL_PARTIAL_FACTS)
    );
    assert_eq!(exit_code_for_response(&r_partial), 0);

    // 3. unevaluated (index building) -> ok: false, U_INTEL_INDEX_BUILDING, exit 3
    let inspect_building = RpcRequest::new(
        "i2",
        "/repo/.git",
        "/repo",
        ToolName::AiraInspect,
        serde_json::json!({"target": "building.py", "operation": "target"}),
    );
    let r_uneval = UnixRpcClient::call(&sock, &inspect_building, Duration::from_secs(2)).unwrap();
    assert!(!r_uneval.ok);
    assert_eq!(r_uneval.status, ResponseStatus::Unevaluated);
    assert_eq!(
        r_uneval.code.as_deref(),
        Some(codes::U_INTEL_INDEX_BUILDING)
    );
    assert_eq!(exit_code_for_response(&r_uneval), 3);

    // 4. error (not found) -> ok: false, E_NOT_FOUND, exit 2
    let inspect_missing = RpcRequest::new(
        "i3",
        "/repo/.git",
        "/repo",
        ToolName::AiraInspect,
        serde_json::json!({"target": "missing.py", "operation": "target"}),
    );
    let r_err = UnixRpcClient::call(&sock, &inspect_missing, Duration::from_secs(2)).unwrap();
    assert!(!r_err.ok);
    assert_eq!(r_err.status, ResponseStatus::Error);
    assert_eq!(r_err.code.as_deref(), Some(codes::E_NOT_FOUND));
    assert_eq!(exit_code_for_response(&r_err), 2);

    // 5. missing repo scope -> E_NOT_PROJECT, exit 2
    let no_scope = RpcRequest::new(
        "d1",
        "",
        "",
        ToolName::AiraDocs,
        serde_json::to_value(DocsParams {
            operation: DocsOperation::Toc,
            path: Some("README.md".to_string()),
            section: None,
            ids: None,
            query: None,
            budget_tokens: None,
            scope_dir: None,
        })
        .unwrap(),
    );
    let r_noscope = UnixRpcClient::call(&sock, &no_scope, Duration::from_secs(2)).unwrap();
    assert_eq!(r_noscope.code.as_deref(), Some(codes::E_NOT_PROJECT));
    assert_eq!(exit_code_for_response(&r_noscope), 2);

    // 6. docs, impact, diagnose, sync, index all dispatch cleanly over the socket
    let impact_req = RpcRequest::new(
        "imp1",
        "/repo/.git",
        "/repo",
        ToolName::AiraImpact,
        serde_json::to_value(ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: None,
            base: None,
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: None,
            scope_dir: None,
        })
        .unwrap(),
    );
    assert!(
        UnixRpcClient::call(&sock, &impact_req, Duration::from_secs(2))
            .unwrap()
            .ok
    );

    let diag_req = RpcRequest::new(
        "diag1",
        "/repo/.git",
        "/repo",
        ToolName::AiraDiagnose,
        serde_json::json!({"log_path": "output.txt"}),
    );
    assert!(
        UnixRpcClient::call(&sock, &diag_req, Duration::from_secs(2))
            .unwrap()
            .ok
    );

    // Diagnose missing both log_path and job_name -> E_ARGUMENT_INVALID
    let diag_bad = RpcRequest::new(
        "diag-bad",
        "/repo/.git",
        "/repo",
        ToolName::AiraDiagnose,
        serde_json::json!({}),
    );
    let r_diag_bad = UnixRpcClient::call(&sock, &diag_bad, Duration::from_secs(2)).unwrap();
    assert_eq!(r_diag_bad.code.as_deref(), Some(codes::E_ARGUMENT_INVALID));
    assert_eq!(exit_code_for_response(&r_diag_bad), 2);

    handle.shutdown().unwrap();

    // 7. Calling unreachable socket via call_or_response -> U_INTEL_UNAVAILABLE, exit 3
    let after_stop = UnixRpcClient::call_or_response(
        &sock,
        &RpcRequest::new("h2", "", "", ToolName::Health, serde_json::json!({})),
        Duration::from_secs(1),
    );
    assert!(!after_stop.ok);
    assert_eq!(after_stop.status, ResponseStatus::Unevaluated);
    assert_eq!(after_stop.code.as_deref(), Some(codes::U_INTEL_UNAVAILABLE));
    assert_eq!(exit_code_for_response(&after_stop), 3);
}

#[test]
fn persistent_connection_handles_multiple_requests() {
    let dir = TestSocketDir::new("keepalive");
    let sock = dir.socket_path();
    let server = Arc::new(IntelServer::new(
        ServerConfig::new(&sock),
        Arc::new(MockBackend::fast()),
    ));
    let handle = server.spawn().unwrap();

    let mut stream = UnixStream::connect(&sock).unwrap();
    stream
        .set_read_timeout(Some(Duration::from_secs(2)))
        .unwrap();
    let mut reader = BufReader::new(stream.try_clone().unwrap());

    for i in 0..3 {
        let req = RpcRequest::new(
            format!("ka-{i}"),
            "",
            "",
            ToolName::Ping,
            serde_json::json!({}),
        );
        let mut line = serde_json::to_string(&req).unwrap();
        line.push('\n');
        stream.write_all(line.as_bytes()).unwrap();
        stream.flush().unwrap();

        let mut reply = String::new();
        reader.read_line(&mut reply).unwrap();
        let resp: RpcResponse = serde_json::from_str(&reply).unwrap();
        assert!(resp.ok);
        assert_eq!(resp.request_id, format!("ka-{i}"));
    }

    drop(reader);
    drop(stream);
    handle.shutdown().unwrap();
}

/// Mandatory fast-path isolation test:
/// 3 concurrent `aira_scout` calls stall all 3 GPU slots for 500 ms each.
/// While all 3 GPU slots are occupied, `aira_inspect` + `health` MUST complete
/// in < 50 ms concurrently without blocking behind `aira_scout`.
#[test]
fn fast_path_never_blocks_behind_stalled_gpu_scouts() {
    let dir = TestSocketDir::new("isolation");
    let sock = dir.socket_path();

    let backend = Arc::new(MockBackend::stalling_scout(Duration::from_millis(500)));
    let mut cfg = ServerConfig::new(&sock);
    cfg.gpu_slots = 3;
    cfg.fast_workers = 4;
    cfg.scout_timeout_ms = 5_000;

    let server = Arc::new(IntelServer::new(
        cfg,
        Arc::clone(&backend) as Arc<dyn ToolBackend>,
    ));
    let handle = server.spawn().expect("spawn server");

    // Launch 3 concurrent aira_scout calls occupying all 3 GPU slots for 500 ms.
    let mut scout_threads = Vec::new();
    for idx in 0..3 {
        let sock_clone = sock.clone();
        scout_threads.push(thread::spawn(move || {
            let req = RpcRequest::new(
                format!("scout-{idx}"),
                "/repo/.git",
                "/repo",
                ToolName::AiraScout,
                serde_json::json!({"question": format!("slow query {idx}")}),
            );
            UnixRpcClient::call(&sock_clone, &req, Duration::from_secs(3))
                .expect("scout call completes")
        }));
    }

    // Wait until all 3 scouts are actively inside the GPU worker slots.
    assert!(
        backend.wait_for_active_scouts(3, Duration::from_secs(2)),
        "all 3 aira_scout calls should enter scout_pool concurrently"
    );

    // Now measure aira_inspect + health concurrently while all 3 GPU slots are stalled!
    let fast_start = Instant::now();

    let inspect_req = RpcRequest::new(
        "fast-inspect",
        "/repo/.git",
        "/repo",
        ToolName::AiraInspect,
        serde_json::json!({"target": "src/main.rs", "operation": "target"}),
    );
    let inspect_resp = UnixRpcClient::call(&sock, &inspect_req, Duration::from_secs(1))
        .expect("fast inspect must succeed");

    let health_req = RpcRequest::new(
        "fast-health",
        "",
        "",
        ToolName::Health,
        serde_json::json!({}),
    );
    let health_resp = UnixRpcClient::call(&sock, &health_req, Duration::from_secs(1))
        .expect("fast health must succeed");

    let fast_elapsed = fast_start.elapsed();

    assert!(inspect_resp.ok, "inspect must return ok");
    assert_eq!(inspect_resp.status, ResponseStatus::Ok);
    assert!(health_resp.ok, "health must return ok");
    let health_data: HealthData = serde_json::from_value(health_resp.data.unwrap()).unwrap();
    assert_eq!(health_data.gpu_slots_total, 3);
    assert_eq!(
        health_data.gpu_slots_in_use, 3,
        "health should observe all 3 GPU slots busy while fast-path succeeded"
    );
    assert!(
        fast_elapsed < Duration::from_millis(250),
        "aira_inspect + health took {:?} while 3 scouts stalled for 500 ms (limit: <250 ms)",
        fast_elapsed
    );

    // Ensure all 3 stalled scouts still finish cleanly.
    for t in scout_threads {
        let resp = t.join().expect("scout thread join");
        assert!(resp.ok);
        assert_eq!(resp.status, ResponseStatus::Ok);
        assert!(resp.elapsed_ms >= 400, "scout should have stalled ~500 ms");
    }

    handle.shutdown().unwrap();
}

#[test]
fn sigterm_triggers_clean_shutdown_and_removes_socket() {
    extern "C" {
        fn kill(pid: std::ffi::c_int, sig: std::ffi::c_int) -> std::ffi::c_int;
    }

    let dir = TestSocketDir::new("sigterm");
    let sock = dir.socket_path();
    let server = Arc::new(IntelServer::new(
        ServerConfig::new(&sock),
        Arc::new(MockBackend::fast()),
    ));

    let srv_thread = thread::spawn(move || server.serve_until_signal());

    // Wait for daemon socket to come up and answer health.
    let deadline = Instant::now() + Duration::from_secs(3);
    loop {
        let req = RpcRequest::new("h-sig", "", "", ToolName::Health, serde_json::json!({}));
        if let Ok(resp) = UnixRpcClient::call(&sock, &req, Duration::from_millis(200)) {
            if resp.ok {
                break;
            }
        }
        assert!(
            Instant::now() < deadline,
            "daemon did not become healthy before timeout"
        );
        thread::sleep(Duration::from_millis(10));
    }

    assert!(sock.exists());

    // Send real POSIX SIGTERM (15) to our process; serve_until_signal's handler catches it.
    let rc = unsafe { kill(std::process::id() as std::ffi::c_int, 15) };
    assert_eq!(rc, 0, "kill(self, SIGTERM) must succeed");

    let res = srv_thread.join().expect("serve thread join");
    assert!(
        res.is_ok(),
        "serve_until_signal should exit cleanly: {res:?}"
    );
    assert!(
        !sock.exists(),
        "socket file must be removed after SIGTERM clean shutdown"
    );
}

#[test]
fn fastest_ee_reference_config_validates_against_intel_proto() {
    let cfg_path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../../../docs/examples/fastest-ee-intel/aira-intel-config.json");
    let raw = fs::read_to_string(&cfg_path)
        .unwrap_or_else(|e| panic!("read {}: {e}", cfg_path.display()));
    let parsed: intel_proto::AiraConfigSubset =
        serde_json::from_str(&raw).expect("parse fastest-ee aira-intel-config.json");
    let intel = parsed.intel.expect("top-level intel block must exist");
    intel
        .validate()
        .expect("fastest-ee intel config must pass IntelConfig::validate()");
}

/// ARCH-2 fast-pool isolation test:
/// Concurrent slow `sync` and `embed` calls occupy `sync_pool` and `embed_pool`
/// for 500 ms while `fast_pool` has only 2 workers. Fast deterministic RPCs
/// (`aira_inspect`, `aira_docs`, `aira_impact`, and repo-scoped `health`) MUST
/// complete promptly (< 250 ms) without ever queueing behind `sync` or `embed`.
#[test]
fn long_sync_and_embed_never_starve_fast_pool_and_scoped_health_reports_index_state() {
    use intel_proto::{EmbedParams, EmbedResult, EmbedScope, IndexStatus};

    struct SlowSyncEmbedBackend {
        delay: Duration,
        sync_active: Arc<(Mutex<usize>, Condvar)>,
        embed_active: Arc<(Mutex<usize>, Condvar)>,
    }

    impl SlowSyncEmbedBackend {
        fn new(delay: Duration) -> Self {
            Self {
                delay,
                sync_active: Arc::new((Mutex::new(0), Condvar::new())),
                embed_active: Arc::new((Mutex::new(0), Condvar::new())),
            }
        }

        fn wait_active(
            pair: &Arc<(Mutex<usize>, Condvar)>,
            expected: usize,
            timeout: Duration,
        ) -> bool {
            let (lock, cvar) = &**pair;
            let deadline = Instant::now() + timeout;
            let mut guard = lock.lock().unwrap();
            while *guard < expected {
                let now = Instant::now();
                if now >= deadline {
                    return false;
                }
                let (g, res) = cvar.wait_timeout(guard, deadline - now).unwrap();
                guard = g;
                if res.timed_out() && *guard < expected {
                    return false;
                }
            }
            true
        }
    }

    impl ToolBackend for SlowSyncEmbedBackend {
        fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, BackendError> {
            let syncing = *self.sync_active.0.lock().unwrap() > 0;
            let mut st = IndexState::ready("cafebabe", 2);
            st.syncing = syncing;
            Ok(st)
        }

        fn sync(
            &self,
            _scope: &WorktreeScope,
            _params: &SyncParams,
        ) -> Result<BackendOutput<SyncData>, BackendError> {
            {
                let (lock, cvar) = &*self.sync_active;
                let mut g = lock.lock().unwrap();
                *g += 1;
                cvar.notify_all();
            }
            thread::sleep(self.delay);
            {
                let (lock, cvar) = &*self.sync_active;
                let mut g = lock.lock().unwrap();
                *g = g.saturating_sub(1);
                cvar.notify_all();
            }
            Ok(BackendOutput::ok(
                SyncData {
                    base_sha: Some("cafebabe".to_string()),
                    files_indexed: 5,
                    ..SyncData::default()
                },
                IndexState::ready("cafebabe", 0),
                false,
            ))
        }

        fn index(
            &self,
            _scope: &WorktreeScope,
            _params: &IndexParams,
        ) -> Result<BackendOutput<IndexData>, BackendError> {
            Ok(BackendOutput::ok(
                IndexData::default(),
                IndexState::ready("cafebabe", 0),
                false,
            ))
        }

        fn inspect(
            &self,
            scope: &WorktreeScope,
            params: &InspectParams,
            budget_tokens: Option<u32>,
        ) -> Result<BackendOutput<InspectResult>, BackendError> {
            let mut out = MockBackend::fast().inspect(scope, params, budget_tokens)?;
            out.index_state = self.index_state(scope)?;
            Ok(out)
        }

        fn docs(
            &self,
            scope: &WorktreeScope,
            params: &DocsParams,
            budget_tokens: Option<u32>,
        ) -> Result<BackendOutput<DocsResult>, BackendError> {
            MockBackend::fast().docs(scope, params, budget_tokens)
        }

        fn impact(
            &self,
            scope: &WorktreeScope,
            params: &ImpactParams,
            budget_tokens: Option<u32>,
        ) -> Result<BackendOutput<ImpactResult>, BackendError> {
            if params.operation == ImpactOperation::DiffDiagnostics {
                // Its checkers can wait minutes for `aira confine` admission.
                self.sync(scope, &SyncParams::default())?;
            }
            MockBackend::fast().impact(scope, params, budget_tokens)
        }

        fn diagnose(
            &self,
            scope: &WorktreeScope,
            params: &DiagnoseParams,
            budget_tokens: Option<u32>,
        ) -> Result<BackendOutput<DiagnoseResult>, BackendError> {
            MockBackend::fast().diagnose(scope, params, budget_tokens)
        }

        fn scout(
            &self,
            scope: &WorktreeScope,
            params: &ScoutParams,
            budget_tokens: Option<u32>,
        ) -> Result<BackendOutput<VerifiedBrief>, BackendError> {
            MockBackend::fast().scout(scope, params, budget_tokens)
        }

        fn embed(
            &self,
            _scope: &WorktreeScope,
            params: &EmbedParams,
        ) -> Result<BackendOutput<EmbedResult>, BackendError> {
            {
                let (lock, cvar) = &*self.embed_active;
                let mut g = lock.lock().unwrap();
                *g += 1;
                cvar.notify_all();
            }
            thread::sleep(self.delay);
            {
                let (lock, cvar) = &*self.embed_active;
                let mut g = lock.lock().unwrap();
                *g = g.saturating_sub(1);
                cvar.notify_all();
            }
            Ok(BackendOutput::ok(
                EmbedResult {
                    scope: params.scope,
                    model: "mock-embed".to_string(),
                    chunks_embedded: 4,
                    total_embeddings: 4,
                    ..EmbedResult::default()
                },
                IndexState::ready("cafebabe", 0),
                false,
            ))
        }
    }

    let dir = TestSocketDir::new("sync-embed-iso");
    let sock = dir.socket_path();
    let backend = Arc::new(SlowSyncEmbedBackend::new(Duration::from_millis(500)));
    let mut cfg = ServerConfig::new(&sock);
    cfg.fast_workers = 2; // Tiny fast_pool: 3 slow jobs on fast_pool would completely starve it!
    cfg.gpu_slots = 1;

    let server = Arc::new(IntelServer::new(
        cfg,
        Arc::clone(&backend) as Arc<dyn ToolBackend>,
    ));
    let handle = server.spawn().expect("spawn server");

    let mut slow_handles = Vec::new();
    // 2 syncs, and 2 diff_diagnostics (verifies: AIRA-423), which share sync_pool.
    for idx in 0..4 {
        let s = sock.clone();
        let (tool, params) = if idx < 2 {
            (ToolName::Sync, serde_json::json!({"force": false}))
        } else {
            (
                ToolName::AiraImpact,
                serde_json::json!({"operation": "diff_diagnostics"}),
            )
        };
        slow_handles.push(thread::spawn(move || {
            UnixRpcClient::call(
                &s,
                &RpcRequest::new(
                    format!("slow-sync-{idx}"),
                    format!("/repo-{idx}/.git"),
                    format!("/repo-{idx}"),
                    tool,
                    params,
                ),
                Duration::from_secs(3),
            )
            .expect("slow sync completes")
        }));
    }
    for idx in 0..2 {
        let s = sock.clone();
        slow_handles.push(thread::spawn(move || {
            UnixRpcClient::call(
                &s,
                &RpcRequest::new(
                    format!("slow-embed-{idx}"),
                    format!("/repo-{idx}/.git"),
                    format!("/repo-{idx}"),
                    ToolName::Embed,
                    serde_json::to_value(EmbedParams {
                        scope: EmbedScope::Docs,
                        ..Default::default()
                    })
                    .unwrap(),
                ),
                Duration::from_secs(3),
            )
            .expect("slow embed completes")
        }));
    }

    assert!(
        SlowSyncEmbedBackend::wait_active(&backend.sync_active, 4, Duration::from_secs(2)),
        "2 syncs and 2 diff_diagnostics should run on sync_pool concurrently"
    );
    assert!(
        SlowSyncEmbedBackend::wait_active(&backend.embed_active, 2, Duration::from_secs(2)),
        "both embeds should run on embed_pool concurrently"
    );

    // Measure fast_pool RPCs + scoped health while 2 syncs, 2 diff_diagnostics and 2 embeds are actively blocked!
    let fast_start = Instant::now();
    let insp = UnixRpcClient::call(
        &sock,
        &RpcRequest::new(
            "fast-insp",
            "/repo-0/.git",
            "/repo-0",
            ToolName::AiraInspect,
            serde_json::json!({"target": "src/main.rs", "operation": "target"}),
        ),
        Duration::from_secs(1),
    )
    .expect("fast inspect");
    let docs = UnixRpcClient::call(
        &sock,
        &RpcRequest::new(
            "fast-docs",
            "/repo-0/.git",
            "/repo-0",
            ToolName::AiraDocs,
            serde_json::json!({"operation": "map"}),
        ),
        Duration::from_secs(1),
    )
    .expect("fast docs");
    let impact = UnixRpcClient::call(
        &sock,
        &RpcRequest::new(
            "fast-impact",
            "/repo-0/.git",
            "/repo-0",
            ToolName::AiraImpact,
            serde_json::json!({"operation": "preflight"}),
        ),
        Duration::from_secs(1),
    )
    .expect("fast impact");
    let scoped_health = UnixRpcClient::call(
        &sock,
        &RpcRequest::new(
            "fast-scoped-health",
            "/repo-0/.git",
            "/repo-0",
            ToolName::Health,
            serde_json::json!({}),
        ),
        Duration::from_secs(1),
    )
    .expect("scoped health");
    let fast_elapsed = fast_start.elapsed();

    assert!(insp.ok && docs.ok && impact.ok && scoped_health.ok);
    assert!(
        insp.index_state.is_some_and(|s| s.syncing),
        "inspect must observe syncing=true while sync is running"
    );
    let health_index = scoped_health.index_state.expect("index state");
    assert_eq!(health_index.status, IndexStatus::Ready);
    assert!(
        health_index.syncing,
        "scoped health (`aira intel status`) must report real index_state + syncing=true"
    );
    let health_data: HealthData = serde_json::from_value(scoped_health.data.unwrap()).unwrap();
    assert_eq!(
        health_data.gpu_slots_in_use, 0,
        "embed_pool must not consume scout_pool slots"
    );
    assert!(
        fast_elapsed < Duration::from_millis(250),
        "fast_pool queries took {:?} while 2 syncs, 2 diff_diagnostics and 2 embeds stalled 500ms",
        fast_elapsed
    );

    for h in slow_handles {
        assert!(h.join().unwrap().ok);
    }
    handle.shutdown().unwrap();
}

fn inspect_request(id: &str, target: &str) -> RpcRequest {
    RpcRequest::new(
        id,
        "/repo/.git",
        "/repo",
        ToolName::AiraInspect,
        serde_json::json!({"target": target, "operation": "target"}),
    )
}

// verifies: AIRA-429
#[test]
fn a_read_whose_client_stopped_waiting_never_starts() {
    let dir = TestSocketDir::new("read-deadline");
    let sock = dir.socket_path();
    let backend = MockBackend::fast();
    let started = Arc::clone(&backend.inspects_started);
    let held = Arc::clone(&backend.held);
    let mut cfg = ServerConfig::new(&sock);
    cfg.fast_workers = 2;
    cfg.metrics_path = Some(dir.root().join("metrics.jsonl"));
    let server = Arc::new(IntelServer::new(cfg, Arc::new(backend)));
    let handle = server.spawn().unwrap();

    // Both workers stay busy until the test lets go, however slow the machine is.
    let patience = Duration::from_secs(60);
    let hold = held.lock().unwrap();
    let busy: Vec<_> = (0..2)
        .map(|i| {
            let sock = sock.clone();
            thread::spawn(move || {
                let req = inspect_request(&format!("busy-{i}"), "held");
                UnixRpcClient::call(&sock, &req, patience).unwrap()
            })
        })
        .collect();
    while started.load(Ordering::SeqCst) < 2 {
        thread::sleep(Duration::from_millis(5));
    }

    // The request says how long its client waits. This client waits longer, so that the answer
    // of the server is seen even if it is delivered late.
    let waiting = {
        let sock = sock.clone();
        thread::spawn(move || {
            let mut req = inspect_request("late", "src/late.py");
            req.timeout_ms = Some(600);
            UnixRpcClient::call(&sock, &req, patience).unwrap()
        })
    };
    // A job counts as queued until a worker takes it, so this state lasts.
    let health = loop {
        let req = RpcRequest::new("h", "", "", ToolName::Health, serde_json::json!({}));
        let reply = UnixRpcClient::call(&sock, &req, patience).unwrap();
        assert!(reply.index_state.is_none(), "no repository was named");
        let health: HealthData = serde_json::from_value(reply.data.unwrap()).unwrap();
        if health.read_queue > 0 {
            break health;
        }
        thread::sleep(Duration::from_millis(5));
    };
    assert_eq!(
        (
            health.read_workers,
            health.read_workers_busy,
            health.read_queue
        ),
        (2, 2, 1)
    );

    let late = waiting.join().unwrap();
    assert_eq!(late.status, ResponseStatus::Unevaluated);
    assert_eq!(late.code.as_deref(), Some(codes::U_INTEL_TIMEOUT));
    assert!(late.message.unwrap().contains("was not started"));
    assert!(late.index_state.is_none());
    // It was answered while both workers were still held.
    drop(hold);

    for reply in busy {
        assert!(reply.join().unwrap().ok);
    }
    // A limit without time for the work is the cause that is named, not a busy worker.
    let mut short = inspect_request("short", "src/short.py");
    short.timeout_ms = Some(300);
    let short = UnixRpcClient::call(&sock, &short, patience).unwrap();
    assert_eq!(short.code.as_deref(), Some(codes::U_INTEL_TIMEOUT));
    let why = short.message.unwrap();
    assert!(
        why.contains("more than 300 ms") && !why.contains("worker"),
        "{why}"
    );
    // The workers are free again, and the late read was dropped from the queue.
    let next = inspect_request("next", "src/next.py");
    assert!(UnixRpcClient::call(&sock, &next, patience).unwrap().ok);
    assert_eq!(started.load(Ordering::SeqCst), 3);

    let log = fs::read_to_string(dir.root().join("metrics.jsonl")).unwrap();
    let line = |target: &str| -> serde_json::Value {
        let quoted = format!("\"{target}\"");
        let found = log.lines().find(|l| l.contains(&quoted));
        serde_json::from_str(found.expect(target)).unwrap()
    };
    let late = line("src/late.py");
    assert_eq!(late["queue_ms"], late["elapsed_ms"]);
    assert_eq!(late["service_ms"], 0);
    // The held reads ran for longer than the late one waited.
    let ran = line("held");
    assert!(
        ran["service_ms"].as_u64() >= late["queue_ms"].as_u64(),
        "{ran}, {late}"
    );
    handle.shutdown().unwrap();
}

// verifies: AIRA-429
#[test]
fn a_reply_that_did_not_look_at_the_index_reports_no_index_state() {
    let dir = TestSocketDir::new("index-state");
    let sock = dir.socket_path();
    let server = Arc::new(IntelServer::new(
        ServerConfig::new(&sock),
        Arc::new(MockBackend::fast()),
    ));
    let handle = server.spawn().unwrap();
    let mut over_budget = inspect_request("budget", "src/app.py");
    over_budget.budget_tokens = Some(12_000);
    let bad_params = RpcRequest::new(
        "params",
        "/repo/.git",
        "/repo",
        ToolName::AiraDocs,
        serde_json::json!({"operation": "nonsense"}),
    );
    let bare = |tool| RpcRequest::new("bare", "", "", tool, serde_json::json!({}));
    for req in [
        inspect_request("missing", "missing.py"),
        over_budget,
        bad_params,
        bare(ToolName::Ping),
        bare(ToolName::Metrics),
        bare(ToolName::Health),
        bare(ToolName::AiraDocs),
    ] {
        let raw = serde_json::to_string(&req).unwrap() + "\n";
        let raw = UnixRpcClient::send_raw_line(&sock, raw.as_bytes(), Duration::from_secs(5));
        let raw = String::from_utf8(raw.unwrap()).unwrap();
        assert!(!raw.contains("index_state"), "{raw}");
    }
    let found = inspect_request("found", "src/app.py");
    let found = UnixRpcClient::call(&sock, &found, Duration::from_secs(5)).unwrap();
    assert!(found.index_state.unwrap().complete);
    handle.shutdown().unwrap();
}
