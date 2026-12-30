//! Hybrid RAG + optional local GPU `aira_scout` engine, verified cheat-sheet
//! cache, and PR-replay evaluation runner.

pub mod cache;
pub mod eval;
pub mod http;
pub mod prompt;
pub mod retrieval;
pub mod scout;

use intel_proto::{ScoutParams, VerifiedBrief};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use intel_verify::{DraftVerifier, VerifyError};
use thiserror::Error;

pub use crate::cache::{
    compute_cited_blobs, git_blob_sha, warm_cache, CacheError, CacheKey, VerifiedBriefCache,
    WarmCacheReport, WarmTarget,
};
pub use crate::eval::{
    run_pr_eval, run_pr_eval_with_engine, PrEvalCase, PrEvalCaseResult, PrEvalReport,
    PrEvalSummary, RecallAtK,
};
pub use crate::http::{
    ChatMessage, GpuSlotPool, HttpError, LocalGpuClient, LoopbackEndpoint, SlotGuard, ToolCall,
    ToolCallFunction,
};
pub use crate::prompt::{
    build_repair_prompt, build_stable_system_prompt, scout_tool_definitions, RepoMapPrefix,
};
pub use crate::retrieval::{
    cosine_similarity_f16, cosine_similarity_f32, f16_to_f32, f32_to_f16, path_in_scope,
    retrieve_hybrid, rrf_fuse_keys, EmbeddingProvider, FusedCandidate, HttpEmbeddingProvider,
    InMemoryVectorIndex, RerankProvider, RerankScore, RetrievalBundle, RetrievalError,
    ScoredVectorHit, VectorIndex, VectorItem, RRF_K,
};
pub use crate::scout::{
    build_partial_facts_brief, handle_scout, parse_scout_draft, LocalScoutEngine,
    DEFAULT_SCOUT_MAX_TOKENS, MAX_TOOL_ITERATIONS,
};

#[derive(Debug, Error)]
pub enum ScoutError {
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("verifier error: {0}")]
    Verify(#[from] VerifyError),
    #[error("http/config error: {0}")]
    Http(#[from] HttpError),
    #[error("cache error: {0}")]
    Cache(#[from] CacheError),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
}

pub trait ScoutEngine: Send + Sync {
    fn scout(
        &self,
        store: &dyn IndexStore,
        verifier: &dyn DraftVerifier,
        scope: &WorktreeScope,
        params: &ScoutParams,
    ) -> Result<VerifiedBrief, ScoutError>;
}

/// Compilable Wave 0 stub retained for downstream crate compatibility.
#[derive(Debug, Default)]
pub struct StubScout;

impl ScoutEngine for StubScout {
    fn scout(
        &self,
        _store: &dyn IndexStore,
        _verifier: &dyn DraftVerifier,
        _scope: &WorktreeScope,
        _params: &ScoutParams,
    ) -> Result<VerifiedBrief, ScoutError> {
        Err(ScoutError::Unimplemented("aira_scout"))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::{BTreeMap, HashMap, VecDeque};
    use std::fs;
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
    use std::sync::{Arc, Mutex};
    use std::thread;
    use std::time::{Duration, Instant};

    use intel_proto::{
        CommitRecord, DocSection, EdgeConfidence, EdgeRecord, GpuConfig, IndexState, IntelConfig,
        LedgerRecord, ResponseStatus, ScoutDraft, SourceSlice, SymbolKind, SymbolRecord,
    };
    use intel_verify::MechanicalVerifier;

    static TEST_SEQ: AtomicU64 = AtomicU64::new(0);

    struct TempWorktree {
        dir: PathBuf,
    }

    impl TempWorktree {
        fn new(label: &str) -> Self {
            let seq = TEST_SEQ.fetch_add(1, Ordering::Relaxed);
            let base = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
                .join("../../target/test-worktrees/intel-scout");
            let dir = base.join(format!("{label}-{}-{seq}", std::process::id()));
            let _ = fs::remove_dir_all(&dir);
            fs::create_dir_all(&dir).expect("create test worktree");
            Self { dir }
        }

        fn write(&self, rel: &str, content: &str) {
            let full = self.dir.join(rel);
            if let Some(parent) = full.parent() {
                fs::create_dir_all(parent).expect("create parent");
            }
            fs::write(full, content).expect("write test file");
        }

        fn scope(&self) -> WorktreeScope {
            WorktreeScope::new(
                self.dir.join(".git").to_string_lossy().into_owned(),
                self.dir.to_string_lossy().into_owned(),
            )
        }
    }

    impl Drop for TempWorktree {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.dir);
        }
    }

    #[derive(Default)]
    struct MockStore {
        symbols: Vec<SymbolRecord>,
        edges: Vec<EdgeRecord>,
        docs: Vec<DocSection>,
        files: Vec<String>,
        ledger: HashMap<String, LedgerRecord>,
        commits: Vec<CommitRecord>,
    }

    impl IndexStore for MockStore {
        fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, StoreError> {
            Ok(IndexState::ready("deadbeef1234", 0))
        }

        fn symbols_in_file(
            &self,
            _scope: &WorktreeScope,
            path: &str,
        ) -> Result<Vec<SymbolRecord>, StoreError> {
            Ok(self
                .symbols
                .iter()
                .filter(|s| s.file == path)
                .cloned()
                .collect())
        }

        fn find_symbols(
            &self,
            _scope: &WorktreeScope,
            query: &str,
            limit: usize,
        ) -> Result<Vec<SymbolRecord>, StoreError> {
            let q = query.to_ascii_lowercase();
            let mut out: Vec<SymbolRecord> = self
                .symbols
                .iter()
                .filter(|s| {
                    s.name.to_ascii_lowercase().contains(&q)
                        || s.qualified_name.to_ascii_lowercase().contains(&q)
                        || s.file.to_ascii_lowercase().contains(&q)
                        || q.split_whitespace()
                            .any(|w| w.len() >= 3 && s.name.to_ascii_lowercase().contains(w))
                })
                .cloned()
                .collect();
            if out.is_empty() {
                out = self.symbols.clone();
            }
            out.truncate(limit);
            Ok(out)
        }

        fn edges_from(
            &self,
            _scope: &WorktreeScope,
            src: &str,
        ) -> Result<Vec<EdgeRecord>, StoreError> {
            Ok(self
                .edges
                .iter()
                .filter(|e| e.src == src)
                .cloned()
                .collect())
        }

        fn edges_to(
            &self,
            _scope: &WorktreeScope,
            dst: &str,
        ) -> Result<Vec<EdgeRecord>, StoreError> {
            Ok(self
                .edges
                .iter()
                .filter(|e| e.dst == dst)
                .cloned()
                .collect())
        }

        fn doc_sections(
            &self,
            _scope: &WorktreeScope,
            path: &str,
        ) -> Result<Vec<DocSection>, StoreError> {
            Ok(self
                .docs
                .iter()
                .filter(|d| d.path == path)
                .cloned()
                .collect())
        }

        fn search_docs(
            &self,
            _scope: &WorktreeScope,
            query: &str,
            limit: usize,
        ) -> Result<Vec<DocSection>, StoreError> {
            let q = query.to_ascii_lowercase();
            let mut out: Vec<DocSection> = self
                .docs
                .iter()
                .filter(|d| {
                    d.heading.to_ascii_lowercase().contains(&q)
                        || d.path.to_ascii_lowercase().contains(&q)
                })
                .cloned()
                .collect();
            if out.is_empty() {
                out = self.docs.clone();
            }
            out.truncate(limit);
            Ok(out)
        }

        fn ledger_entry(
            &self,
            _scope: &WorktreeScope,
            id: &str,
        ) -> Result<Option<LedgerRecord>, StoreError> {
            Ok(self.ledger.get(id).cloned())
        }

        fn recent_commits(
            &self,
            _scope: &WorktreeScope,
            path: Option<&str>,
            limit: usize,
        ) -> Result<Vec<CommitRecord>, StoreError> {
            let mut out: Vec<CommitRecord> = self
                .commits
                .iter()
                .filter(|c| match path {
                    Some(p) => c.files.iter().any(|f| f == p),
                    None => true,
                })
                .cloned()
                .collect();
            out.truncate(limit);
            Ok(out)
        }

        fn read_worktree_lines(
            &self,
            _scope: &WorktreeScope,
            path: &str,
            _start_line: u32,
            _end_line: u32,
        ) -> Result<SourceSlice, StoreError> {
            Err(StoreError::NotFound(path.to_string()))
        }

        fn find_files(
            &self,
            _scope: &WorktreeScope,
            query: &str,
            limit: usize,
        ) -> Result<Vec<String>, StoreError> {
            let q = query.to_ascii_lowercase();
            let mut out: Vec<String> = self
                .files
                .iter()
                .filter(|p| {
                    let pl = p.to_ascii_lowercase();
                    pl.contains(&q) || q.split_whitespace().any(|w| w.len() >= 3 && pl.contains(w))
                })
                .cloned()
                .collect();
            out.truncate(limit);
            Ok(out)
        }
    }

    enum MockHttpAction {
        Json200(String),
        Status(u16, String),
        Hang(Duration),
        CloseImmediately,
    }

    struct MockHttpServer {
        url: String,
        stop: Arc<AtomicBool>,
        received_bodies: Arc<Mutex<Vec<String>>>,
        call_count: Arc<AtomicUsize>,
        handle: Option<thread::JoinHandle<()>>,
    }

    impl MockHttpServer {
        fn start(actions: Vec<MockHttpAction>) -> Self {
            let listener = TcpListener::bind("127.0.0.1:0").expect("bind loopback mock server");
            let addr = listener.local_addr().expect("local addr");
            listener
                .set_nonblocking(true)
                .expect("nonblocking listener");
            let stop = Arc::new(AtomicBool::new(false));
            let stop_clone = Arc::clone(&stop);
            let queue = Arc::new(Mutex::new(VecDeque::from(actions)));
            let received_bodies = Arc::new(Mutex::new(Vec::new()));
            let bodies_clone = Arc::clone(&received_bodies);
            let call_count = Arc::new(AtomicUsize::new(0));
            let count_clone = Arc::clone(&call_count);

            let handle = thread::spawn(move || {
                while !stop_clone.load(Ordering::Acquire) {
                    match listener.accept() {
                        Ok((mut stream, _)) => {
                            let _ = stream.set_nonblocking(false);
                            let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                            let req_body = read_http_request_body(&mut stream);
                            bodies_clone.lock().unwrap().push(req_body);
                            count_clone.fetch_add(1, Ordering::AcqRel);

                            let action = queue.lock().unwrap().pop_front();
                            match action {
                                Some(MockHttpAction::Json200(body)) => {
                                    let resp = format!(
                                        "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                                        body.len(),
                                        body
                                    );
                                    let _ = stream.write_all(resp.as_bytes());
                                    let _ = stream.flush();
                                }
                                Some(MockHttpAction::Status(code, body)) => {
                                    let resp = format!(
                                        "HTTP/1.1 {code} ERR\r\nContent-Type: text/plain\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                                        body.len(),
                                        body
                                    );
                                    let _ = stream.write_all(resp.as_bytes());
                                    let _ = stream.flush();
                                }
                                Some(MockHttpAction::Hang(dur)) => {
                                    // Sleep in small increments so Drop can join promptly.
                                    let until = Instant::now() + dur;
                                    while Instant::now() < until
                                        && !stop_clone.load(Ordering::Acquire)
                                    {
                                        thread::sleep(Duration::from_millis(20));
                                    }
                                }
                                Some(MockHttpAction::CloseImmediately) | None => {
                                    drop(stream);
                                }
                            }
                        }
                        Err(err) if err.kind() == std::io::ErrorKind::WouldBlock => {
                            thread::sleep(Duration::from_millis(5));
                        }
                        Err(_) => break,
                    }
                }
            });

            Self {
                url: format!("http://127.0.0.1:{}/v1", addr.port()),
                stop,
                received_bodies,
                call_count,
                handle: Some(handle),
            }
        }

        fn calls(&self) -> usize {
            self.call_count.load(Ordering::Acquire)
        }

        fn bodies(&self) -> Vec<String> {
            self.received_bodies.lock().unwrap().clone()
        }
    }

    impl Drop for MockHttpServer {
        fn drop(&mut self) {
            self.stop.store(true, Ordering::Release);
            if let Some(h) = self.handle.take() {
                let _ = h.join();
            }
        }
    }

    fn read_http_request_body(stream: &mut std::net::TcpStream) -> String {
        let mut raw = Vec::new();
        let mut buf = [0u8; 4096];
        let mut header_end = None;
        let mut content_len = 0usize;
        while let Ok(n) = stream.read(&mut buf) {
            if n == 0 {
                break;
            }
            raw.extend_from_slice(&buf[..n]);
            if header_end.is_none() {
                if let Some(pos) = raw.windows(4).position(|w| w == b"\r\n\r\n") {
                    header_end = Some(pos + 4);
                    let headers = String::from_utf8_lossy(&raw[..pos]);
                    for line in headers.lines() {
                        if let Some((k, v)) = line.split_once(':') {
                            if k.trim().eq_ignore_ascii_case("content-length") {
                                content_len = v.trim().parse().unwrap_or(0);
                            }
                        }
                    }
                }
            }
            if let Some(hend) = header_end {
                if raw.len().saturating_sub(hend) >= content_len {
                    break;
                }
            }
        }
        match header_end {
            Some(hend) => String::from_utf8_lossy(&raw[hend..]).into_owned(),
            None => String::new(),
        }
    }

    fn chat_completion_json(content: &str) -> String {
        serde_json::json!({
            "choices": [{
                "message": {
                    "role": "assistant",
                    "content": content
                }
            }]
        })
        .to_string()
    }

    fn build_fixture(label: &str) -> (TempWorktree, MockStore) {
        let wt = TempWorktree::new(label);
        wt.write(
            "services/a/client.py",
            "import mesh\n# api_key=SUPERSECRETTOKEN123456\ndef call_b(payload):\n    return mesh.invoke('b', payload)\n",
        );
        wt.write(
            "services/a/test_client.py",
            "def test_call_b():\n    assert call_b({}) is not None\n",
        );
        wt.write(
            "docs/architecture/mesh.md",
            "# Mesh Routing\n\nService A calls Service B via mesh.invoke.\n",
        );

        let mut store = MockStore::default();
        store.symbols.push(SymbolRecord {
            id: "services/a/client.py::call_b".to_string(),
            name: "call_b".to_string(),
            qualified_name: "services/a/client.py::call_b".to_string(),
            kind: SymbolKind::Function,
            language: "python".to_string(),
            file: "services/a/client.py".to_string(),
            start_line: 3,
            end_line: 4,
            signature: Some("def call_b(payload):".to_string()),
            doc: None,
            parent_symbol: None,
            is_test: false,
            blob_sha: None,
        });
        store.symbols.push(SymbolRecord {
            id: "services/a/test_client.py::test_call_b".to_string(),
            name: "test_call_b".to_string(),
            qualified_name: "services/a/test_client.py::test_call_b".to_string(),
            kind: SymbolKind::Function,
            language: "python".to_string(),
            file: "services/a/test_client.py".to_string(),
            start_line: 1,
            end_line: 2,
            signature: Some("def test_call_b():".to_string()),
            doc: None,
            parent_symbol: None,
            is_test: true,
            blob_sha: None,
        });
        store.edges.push(EdgeRecord {
            src: "services/a/client.py::call_b".to_string(),
            dst: "services/b/handler.py::handle".to_string(),
            kind: "mesh_calls".to_string(),
            file: "services/a/client.py".to_string(),
            line: 4,
            confidence: EdgeConfidence::Plugin,
            meta: None,
        });
        store.docs.push(DocSection {
            path: "docs/architecture/mesh.md".to_string(),
            heading: "Mesh Routing".to_string(),
            level: 1,
            section_num: None,
            slug: "mesh-routing".to_string(),
            start_line: 1,
            end_line: 3,
            token_estimate: 12,
            weight: 100,
            retired: false,
            blob_sha: None,
        });
        store.ledger.insert(
            "VR-207".to_string(),
            LedgerRecord {
                id: "VR-207".to_string(),
                class: Some("requirement".to_string()),
                status: "active".to_string(),
                is_dead: false,
                title: "Mesh transport invariant".to_string(),
                file: ".aira/entries/VR-207.md".to_string(),
                fields: BTreeMap::new(),
                body_excerpt: None,
            },
        );
        store.commits.push(CommitRecord {
            sha: "1111222233334444555566667777888899990000".to_string(),
            short_sha: "11112222".to_string(),
            author: "dev".to_string(),
            timestamp: 1_700_000_000,
            subject: "Wire call_b mesh invocation for VR-207".to_string(),
            files: vec!["services/a/client.py".to_string()],
            ledger_ids: vec!["VR-207".to_string()],
        });

        (wt, store)
    }

    fn valid_draft_json() -> String {
        serde_json::to_string(&ScoutDraft {
            claims: vec![intel_proto::DraftClaim {
                text: "call_b invokes Service B over mesh".to_string(),
                evidence_ids: vec!["e1".to_string()],
            }],
            citations: vec![intel_proto::DraftCitation {
                id: "e1".to_string(),
                path: "services/a/client.py".to_string(),
                start_line: 3,
                end_line: 4,
                anchor: "def call_b(".to_string(),
            }],
            edges: vec![intel_proto::DraftEdge {
                src: "services/a/client.py::call_b".to_string(),
                dst: "services/b/handler.py::handle".to_string(),
                kind: "mesh_calls".to_string(),
            }],
            ledger_ids: vec!["VR-207".to_string()],
            test_targets: vec!["services/a/test_client.py".to_string()],
            gaps: vec![],
        })
        .unwrap()
    }

    #[test]
    fn rejects_non_localhost_llm_url() {
        let cfg = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some("https://example.com/v1".to_string()),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let err = LocalScoutEngine::new(cfg).unwrap_err();
        assert!(matches!(
            err,
            ScoutError::Http(HttpError::NonLoopbackUrl(_))
        ));
    }

    #[test]
    fn bad_draft_then_repaired_draft_succeeds_and_redacts_prompt_secrets() {
        let (wt, store) = build_fixture("retry-repair");

        // First response has wrong line range (lines 1..2 instead of 3..4) and fabricated edge;
        // second response is repaired cleanly.
        let bad_draft = serde_json::to_string(&ScoutDraft {
            claims: vec![intel_proto::DraftClaim {
                text: "call_b invokes Service B".to_string(),
                evidence_ids: vec!["e1".to_string()],
            }],
            citations: vec![intel_proto::DraftCitation {
                id: "e1".to_string(),
                path: "services/a/client.py".to_string(),
                start_line: 1,
                end_line: 2,
                anchor: "def call_b(".to_string(),
            }],
            edges: vec![intel_proto::DraftEdge {
                src: "services/a/client.py::call_b".to_string(),
                dst: "services/ghost.py::nope".to_string(),
                kind: "calls".to_string(),
            }],
            ledger_ids: vec!["VR-207".to_string()],
            test_targets: vec!["services/a/test_client.py".to_string()],
            gaps: vec![],
        })
        .unwrap();

        let server = MockHttpServer::start(vec![
            MockHttpAction::Json200(chat_completion_json(&bad_draft)),
            MockHttpAction::Json200(chat_completion_json(&valid_draft_json())),
        ]);

        let cfg = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server.url.clone()),
                scout_timeout_ms: Some(3000),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };

        let brief = handle_scout(
            &store,
            &wt.scope(),
            &cfg,
            &ScoutParams {
                question: "How does call_b reach Service B for VR-207?".to_string(),
                scope: None,
                max_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("scout succeeds after repair");

        assert_eq!(brief.status, ResponseStatus::Ok);
        assert_eq!(brief.retries_used, 1);
        assert_eq!(server.calls(), 2);

        // Verify repair diff was sent on retry AND raw secret was redacted before LLM call.
        let bodies = server.bodies();
        assert_eq!(bodies.len(), 2);
        assert!(bodies[1].contains("VERIFICATION_FAILED"));
        assert!(bodies[1].contains("anchor_mismatch"));
        for body in &bodies {
            assert!(
                !body.contains("SUPERSECRETTOKEN123456"),
                "secret must never reach local LLM"
            );
        }
    }

    #[test]
    fn fail_closed_on_503_killed_and_hanging_server_within_timeout() {
        let (wt, store) = build_fixture("fail-closed");

        // 1. HTTP 503
        let server_503 = MockHttpServer::start(vec![MockHttpAction::Status(
            503,
            "model overloaded".to_string(),
        )]);
        let cfg_503 = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server_503.url.clone()),
                scout_timeout_ms: Some(1500),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let brief_503 = handle_scout(
            &store,
            &wt.scope(),
            &cfg_503,
            &ScoutParams {
                question: "call_b VR-207".to_string(),
                scope: None,
                max_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("503 degrades cleanly");
        assert_eq!(brief_503.status, ResponseStatus::PartialFactsOnly);
        assert!(brief_503.claims.is_empty());
        assert!(!brief_503.citations.is_empty());
        assert!(!brief_503.gaps.is_empty());

        // 2. Killed / immediately closed socket
        let server_killed = MockHttpServer::start(vec![MockHttpAction::CloseImmediately]);
        let cfg_killed = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server_killed.url.clone()),
                scout_timeout_ms: Some(1500),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let brief_killed = handle_scout(
            &store,
            &wt.scope(),
            &cfg_killed,
            &ScoutParams {
                question: "call_b VR-207".to_string(),
                scope: None,
                max_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("killed server degrades cleanly");
        assert_eq!(brief_killed.status, ResponseStatus::PartialFactsOnly);
        assert!(brief_killed.claims.is_empty());
        assert!(!brief_killed.citations.is_empty());
        assert!(!brief_killed.gaps.is_empty());

        // 3. Hanging server past timeout (must return promptly without hanging!)
        let server_hang =
            MockHttpServer::start(vec![MockHttpAction::Hang(Duration::from_secs(10))]);
        let cfg_hang = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server_hang.url.clone()),
                scout_timeout_ms: Some(250),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let start = Instant::now();
        let brief_hang = handle_scout(
            &store,
            &wt.scope(),
            &cfg_hang,
            &ScoutParams {
                question: "call_b VR-207".to_string(),
                scope: None,
                max_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("hanging server degrades within timeout");
        let elapsed = start.elapsed();
        assert_eq!(brief_hang.status, ResponseStatus::PartialFactsOnly);
        assert!(brief_hang.claims.is_empty());
        assert!(!brief_hang.citations.is_empty());
        assert!(brief_hang.gaps.iter().any(|g| g.contains("timed out")));
        assert!(
            elapsed < Duration::from_millis(1200),
            "timeout degraded too slowly: {elapsed:?}"
        );
    }

    #[test]
    fn slot_saturation_degrades_immediately_without_blocking() {
        let (wt, store) = build_fixture("slot-sat");
        let server = MockHttpServer::start(vec![MockHttpAction::Json200(chat_completion_json(
            &valid_draft_json(),
        ))]);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server.url.clone()),
                max_slots: Some(1),
                scout_timeout_ms: Some(2000),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let engine = LocalScoutEngine::new(cfg.clone()).unwrap();
        let verifier = MechanicalVerifier::new(cfg);

        // Hold the sole slot.
        let _held = engine.slot_pool().try_acquire().expect("hold sole slot");
        let start = Instant::now();
        let brief = engine
            .scout(
                &store,
                &verifier,
                &wt.scope(),
                &ScoutParams {
                    question: "call_b".to_string(),
                    scope: None,
                    max_tokens: Some(600),
                    scope_dir: None,
                },
            )
            .expect("degrades on saturation");
        assert_eq!(brief.status, ResponseStatus::PartialFactsOnly);
        assert!(brief.gaps.iter().any(|g| g.contains("saturated")));
        assert_eq!(server.calls(), 0, "must not call GPU when slots saturated");
        assert!(start.elapsed() < Duration::from_millis(500));
    }

    #[test]
    fn verified_cache_refuses_unverified_briefs_and_invalidates_on_blob_change() {
        let (wt, store) = build_fixture("cache");
        let server = MockHttpServer::start(vec![MockHttpAction::Json200(chat_completion_json(
            &valid_draft_json(),
        ))]);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server.url.clone()),
                scout_timeout_ms: Some(2000),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let engine = LocalScoutEngine::new(cfg.clone()).unwrap();
        let verifier = MechanicalVerifier::new(cfg.clone());
        let cache = engine.cache();

        // Refuses to insert partial_facts_only brief.
        let partial = VerifiedBrief {
            status: ResponseStatus::PartialFactsOnly,
            claims: vec![],
            citations: vec![],
            edges: vec![],
            ledger_entries: vec![],
            test_targets: vec![],
            budget_tokens_used: 10,
            retired_warnings: vec![],
            gaps: vec!["gpu down".to_string()],
            retries_used: 0,
        };
        assert!(matches!(
            cache.insert_verified(&store, &wt.scope(), &cfg, "bad", partial, 600),
            Err(CacheError::NotVerifiedStatus(
                ResponseStatus::PartialFactsOnly
            ))
        ));

        // Refuses to insert forged status=Ok brief with bad anchor.
        let forged = VerifiedBrief {
            status: ResponseStatus::Ok,
            claims: vec![intel_proto::DraftClaim {
                text: "forged".to_string(),
                evidence_ids: vec!["e1".to_string()],
            }],
            citations: vec![intel_proto::VerifiedCitation {
                id: "e1".to_string(),
                path: "services/a/client.py".to_string(),
                start_line: 3,
                end_line: 4,
                anchor: "NON_EXISTENT_ANCHOR".to_string(),
                snippet: None,
                retired: false,
            }],
            edges: vec![],
            ledger_entries: vec![],
            test_targets: vec![],
            budget_tokens_used: 20,
            retired_warnings: vec![],
            gaps: vec![],
            retries_used: 0,
        };
        assert!(matches!(
            cache.insert_verified(&store, &wt.scope(), &cfg, "forged", forged, 600),
            Err(CacheError::FailedVerification(_))
        ));

        // warm_cache populates verified entry.
        let report = warm_cache(
            &engine,
            &cache,
            &store,
            &verifier,
            &wt.scope(),
            &cfg,
            &[WarmTarget {
                scope_key: "flow:mesh".to_string(),
                question: "How does call_b work?".to_string(),
                scope: None,
                max_tokens: Some(600),
            }],
        );
        assert_eq!(report.attempted, 1);
        assert_eq!(report.cached, 1);
        assert!(cache.get(&wt.scope(), "flow:mesh").is_some());

        // Modify cited file -> blob SHA changes -> cache automatically invalidates!
        wt.write(
            "services/a/client.py",
            "import mesh\n# changed\ndef call_b(payload):\n    return mesh.invoke('b', payload)\n",
        );
        assert!(
            cache.get(&wt.scope(), "flow:mesh").is_none(),
            "cache must invalidate automatically when any cited file blob SHA changes"
        );
    }

    #[test]
    fn pr_replay_eval_computes_recall_pass_rates_latency_and_markdown() {
        let (wt, store) = build_fixture("pr-eval");
        let server = MockHttpServer::start(vec![
            MockHttpAction::Json200(chat_completion_json(&valid_draft_json())),
            MockHttpAction::Status(503, "busy".to_string()),
        ]);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server.url.clone()),
                scout_timeout_ms: Some(2000),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };

        let cases = vec![
            PrEvalCase {
                pr_id: "PR-101".to_string(),
                parent_sha: "abc12345deadbeef".to_string(),
                title: "Fix call_b mesh routing for VR-207".to_string(),
                body: "Ensure Service A calls Service B cleanly".to_string(),
                scope: None,
                max_tokens: Some(600),
                ground_truth_files: vec!["services/a/client.py".to_string()],
                ground_truth_tests: vec!["services/a/test_client.py".to_string()],
                ground_truth_ledger_ids: vec!["VR-207".to_string()],
            },
            PrEvalCase {
                pr_id: "PR-102".to_string(),
                parent_sha: "def67890cafebabe".to_string(),
                title: "Update call_b retry logic".to_string(),
                body: "Touches client.py".to_string(),
                scope: None,
                max_tokens: Some(600),
                ground_truth_files: vec!["services/a/client.py".to_string()],
                ground_truth_tests: vec!["services/a/test_client.py".to_string()],
                ground_truth_ledger_ids: vec!["VR-207".to_string()],
            },
        ];

        let report = run_pr_eval(&store, &wt.scope(), &cfg, &cases).expect("pr eval runs");
        assert_eq!(report.summary.total_cases, 2);
        assert!((report.summary.file_recall.recall_at_5 - 1.0).abs() < 1e-6);
        assert!((report.summary.test_recall.recall_at_5 - 1.0).abs() < 1e-6);
        assert!((report.summary.ledger_recall - 1.0).abs() < 1e-6);
        assert!((report.summary.first_pass_rate - 0.5).abs() < 1e-6);
        assert!((report.summary.post_repair_pass_rate - 0.5).abs() < 1e-6);
        assert!(report.markdown.contains("PR-101"));
        assert!(report.markdown.contains("File Recall@5 / @10 / @20"));
        let json_str = report.to_json_pretty().expect("serialize eval json");
        assert!(json_str.contains("post_repair_pass_rate"));
    }

    #[test]
    fn bounded_tool_loop_executes_read_only_tools_and_redacts_secrets() {
        let (wt, store) = build_fixture("tool-loop");
        let tool_call_resp = serde_json::json!({
            "choices": [{
                "message": {
                    "role": "assistant",
                    "content": null,
                    "tool_calls": [
                        {
                            "id": "tc-1",
                            "type": "function",
                            "function": {
                                "name": "read_lines",
                                "arguments": "{\"path\":\"services/a/client.py\",\"start_line\":1,\"end_line\":4}"
                            }
                        },
                        {
                            "id": "tc-2",
                            "type": "function",
                            "function": {
                                "name": "edges_from",
                                "arguments": "{\"src\":\"services/a/client.py::call_b\"}"
                            }
                        }
                    ]
                }
            }]
        })
        .to_string();

        let server = MockHttpServer::start(vec![
            MockHttpAction::Json200(tool_call_resp),
            MockHttpAction::Json200(chat_completion_json(&valid_draft_json())),
        ]);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server.url.clone()),
                scout_timeout_ms: Some(3000),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let brief = handle_scout(
            &store,
            &wt.scope(),
            &cfg,
            &ScoutParams {
                question: "Inspect call_b".to_string(),
                scope: None,
                max_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("tool loop succeeds");
        assert_eq!(brief.status, ResponseStatus::Ok);
        assert_eq!(brief.retries_used, 0);
        assert_eq!(server.calls(), 2);

        let bodies = server.bodies();
        assert!(bodies[1].contains("mesh_calls"));
        assert!(bodies[1].contains("[REDACTED]"));
        assert!(!bodies[1].contains("SUPERSECRETTOKEN123456"));
    }

    #[test]
    fn retries_exhausted_strips_all_unverified_prose_and_degrades_fail_closed() {
        let (wt, store) = build_fixture("retries-exhausted");
        let bad_draft = serde_json::to_string(&ScoutDraft {
            claims: vec![intel_proto::DraftClaim {
                text: "HALLUCINATED CLAIM THAT MUST BE STRIPPED".to_string(),
                evidence_ids: vec!["e1".to_string()],
            }],
            citations: vec![intel_proto::DraftCitation {
                id: "e1".to_string(),
                path: "services/a/client.py".to_string(),
                start_line: 1,
                end_line: 2,
                anchor: "FABRICATED_SYMBOL".to_string(),
            }],
            edges: vec![],
            ledger_ids: vec![],
            test_targets: vec![],
            gaps: vec![],
        })
        .unwrap();

        // 1 initial + 2 retries = 3 rejected drafts
        let server = MockHttpServer::start(vec![
            MockHttpAction::Json200(chat_completion_json(&bad_draft)),
            MockHttpAction::Json200(chat_completion_json(&bad_draft)),
            MockHttpAction::Json200(chat_completion_json(&bad_draft)),
        ]);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(server.url.clone()),
                scout_timeout_ms: Some(3000),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };

        let brief = handle_scout(
            &store,
            &wt.scope(),
            &cfg,
            &ScoutParams {
                question: "How does call_b work for VR-207?".to_string(),
                scope: None,
                max_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("degrades fail-closed");

        assert_eq!(brief.status, ResponseStatus::PartialFactsOnly);
        assert_eq!(brief.retries_used, intel_proto::MAX_SCOUT_RETRIES);
        assert_eq!(server.calls(), 3);
        assert!(
            brief.claims.is_empty(),
            "all unverified LLM prose must be stripped"
        );
        assert!(!brief.citations.is_empty());
        assert!(brief.gaps.iter().any(|g| g.contains("repair retries")));
    }

    #[test]
    fn unconfigured_gpu_degrades_immediately_with_verified_facts() {
        let (wt, store) = build_fixture("no-gpu");
        let cfg = IntelConfig::default();
        let brief = handle_scout(
            &store,
            &wt.scope(),
            &cfg,
            &ScoutParams {
                question: "call_b VR-207".to_string(),
                scope: None,
                max_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("unconfigured gpu degrades cleanly");
        assert_eq!(brief.status, ResponseStatus::PartialFactsOnly);
        assert!(brief.claims.is_empty());
        assert!(!brief.citations.is_empty());
        assert!(!brief.edges.is_empty());
        assert!(!brief.ledger_entries.is_empty());
        assert!(brief.gaps.iter().any(|g| g.contains("not configured")));
    }

    #[test]
    fn hybrid_retrieval_with_http_embeddings_and_rerank() {
        let (wt, store) = build_fixture("hybrid-embed");
        let embed_resp = serde_json::json!({
            "data": [{ "index": 0, "embedding": [1.0, 0.0, 0.0] }]
        })
        .to_string();
        let rerank_resp = serde_json::json!({
            "results": [
                { "index": 1, "relevance_score": 0.99 },
                { "index": 0, "relevance_score": 0.50 }
            ]
        })
        .to_string();
        let embed_server = MockHttpServer::start(vec![
            MockHttpAction::Json200(embed_resp),
            MockHttpAction::Json200(rerank_resp),
        ]);

        let cfg = IntelConfig {
            gpu: GpuConfig {
                embed_url: Some(embed_server.url.clone()),
                scout_timeout_ms: Some(2000),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let vindex = Arc::new(InMemoryVectorIndex::new_f16());
        vindex.upsert_f32(
            VectorItem {
                id: "vec-mesh-doc".to_string(),
                path: "docs/architecture/mesh.md".to_string(),
                start_line: 1,
                end_line: 3,
                kind: "doc".to_string(),
                preview: "Mesh Routing".to_string(),
            },
            &[0.99, 0.01, 0.0],
        );

        let engine = LocalScoutEngine::new(cfg)
            .unwrap()
            .with_vector_index(vindex);
        let bundle = engine
            .retrieve(&store, &wt.scope(), "mesh routing call_b", None)
            .expect("hybrid retrieve");

        assert!(bundle.candidates.len() >= 2);
        assert_eq!(embed_server.calls(), 2, "expected /embeddings + /rerank");
    }

    #[test]
    fn retrieval_fuses_find_files_lane_into_rrf() {
        let (wt, mut store) = build_fixture("find-files-rrf");
        wt.write(
            "payments/stripe_webhook.py",
            "def verify_sig(payload):\n    return True\n",
        );
        store.files.push("payments/stripe_webhook.py".to_string());

        let engine = LocalScoutEngine::new(IntelConfig::default()).unwrap();
        let bundle = engine
            .retrieve(&store, &wt.scope(), "stripe webhook signature", None)
            .expect("retrieve with file lane");

        assert!(
            bundle
                .candidates
                .iter()
                .any(|c| c.source_kind == "file" && c.path == "payments/stripe_webhook.py"),
            "expected find_files candidate in RRF bundle: {:?}",
            bundle.candidates
        );
    }

    #[test]
    fn pr_eval_empty_ground_truth_does_not_inflate_test_or_ledger_recall() {
        let (wt, store) = build_fixture("eval-empty-gt");
        let cfg = IntelConfig::default();

        // Case 1 has non-empty test GT (miss -> 0.0) and empty ledger GT (None).
        // Case 2 has empty test GT (None) and non-empty ledger GT (hit -> 1.0).
        // Case 3 has BOTH empty test GT and empty ledger GT.
        let cases = vec![
            PrEvalCase {
                pr_id: "PR-1".to_string(),
                parent_sha: "aaaa1111".to_string(),
                title: "Touch call_b".to_string(),
                body: String::new(),
                scope: None,
                max_tokens: Some(400),
                ground_truth_files: vec!["services/a/client.py".to_string()],
                ground_truth_tests: vec!["tests/nonexistent_test.py".to_string()],
                ground_truth_ledger_ids: vec![],
            },
            PrEvalCase {
                pr_id: "PR-2".to_string(),
                parent_sha: "bbbb2222".to_string(),
                title: "Fix VR-207 in call_b".to_string(),
                body: String::new(),
                scope: None,
                max_tokens: Some(400),
                ground_truth_files: vec!["services/a/client.py".to_string()],
                ground_truth_tests: vec![],
                ground_truth_ledger_ids: vec!["VR-207".to_string()],
            },
            PrEvalCase {
                pr_id: "PR-3".to_string(),
                parent_sha: "cccc3333".to_string(),
                title: "Docs tweak for call_b".to_string(),
                body: String::new(),
                scope: None,
                max_tokens: Some(400),
                ground_truth_files: vec!["services/a/client.py".to_string()],
                ground_truth_tests: vec![],
                ground_truth_ledger_ids: vec![],
            },
        ];

        let report = run_pr_eval(&store, &wt.scope(), &cfg, &cases).expect("eval runs");
        assert_eq!(report.summary.total_cases, 3);
        assert_eq!(report.test_cases_with_gt, 1);
        assert_eq!(report.summary.test_cases_with_gt, 1);
        assert_eq!(report.ledger_cases_with_gt, 1);
        assert_eq!(report.summary.ledger_cases_with_gt, 1);

        // PR-1 missed its test GT (0.0); PR-2 & PR-3 had empty test GT so they MUST NOT
        // inflate test_recall to 0.67! Mean strictly over test_cases_with_gt == 0.0.
        assert!(
            report.summary.test_recall.recall_at_5.abs() < 1e-6,
            "expected honest 0.0 test recall, got {}",
            report.summary.test_recall.recall_at_5
        );
        assert!(report.cases[0].test_recall.is_some());
        assert!(report.cases[1].test_recall.is_none());
        assert!(report.cases[2].test_recall.is_none());

        // PR-2 hit VR-207 (1.0); PR-1 & PR-3 had empty ledger GT.
        assert!((report.summary.ledger_recall - 1.0).abs() < 1e-6);
        assert!(report.cases[0].ledger_recall.is_none());
        assert_eq!(report.cases[1].ledger_recall, Some(1.0));
        assert!(report.cases[2].ledger_recall.is_none());
        assert!(report.markdown.contains("| n/a |"));

        // When zero cases have test or ledger GT, recall must be 0.0 (never 1.0) and markdown says n/a.
        let all_empty = run_pr_eval(&store, &wt.scope(), &cfg, &cases[2..3]).expect("eval empty");
        assert_eq!(all_empty.test_cases_with_gt, 0);
        assert_eq!(all_empty.ledger_cases_with_gt, 0);
        assert_eq!(all_empty.summary.test_recall.recall_at_5, 0.0);
        assert_eq!(all_empty.summary.ledger_recall, 0.0);
        assert!(all_empty.markdown.contains("n/a (0 cases with GT)"));
    }
}
