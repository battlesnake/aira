//! Grounded `aira_scout` loop with bounded read-only tool calls (max 3),
//! mechanical verifier gate with structured repair retries (max 2),
//! concurrency slot pool, hard wall-clock deadline, and fail-closed
//! `partial_facts_only` degradation.

use std::collections::{BTreeSet, HashSet};
use std::fs;
use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, Instant};

use intel_proto::{
    estimate_tokens, redact_secrets_str, IntelConfig, ResponseStatus, ScoutDraft, ScoutParams,
    VerifiedBrief, VerifiedCitation, DEFAULT_MAX_INPUT_PROMPT_TOKENS, MAX_BUDGET_TOKENS,
    MAX_SCOUT_RETRIES,
};
use intel_store::{IndexStore, WorktreeScope};
use intel_verify::{
    normalize_rel_path, resolve_worktree_path, DraftVerifier, MechanicalVerifier,
    VerificationOutcome,
};
use serde_json::{json, Value};

use crate::cache::VerifiedBriefCache;
use crate::http::{ChatMessage, GpuSlotPool, HttpError, LocalGpuClient, ToolCall};
use crate::prompt::{
    build_repair_prompt, build_stable_system_prompt, scout_tool_definitions,
    trim_messages_to_input_budget, RepoMapPrefix,
};
use crate::retrieval::{
    read_redacted_slice, retrieve_hybrid, EmbeddingProvider, HttpEmbeddingProvider, RerankProvider,
    RetrievalBundle, VectorIndex,
};
use crate::{ScoutEngine, ScoutError};

/// Maximum number of local LLM read-only tool iterations before forcing draft emission.
pub const MAX_TOOL_ITERATIONS: usize = 3;

/// Default token cap for `aira_scout` when `ScoutParams.max_tokens` is omitted.
pub const DEFAULT_SCOUT_MAX_TOKENS: u32 = 600;

/// Production `aira_scout` engine combining hybrid retrieval, local GPU sidecar
/// calls, bounded tool/repair loops, verified cheat-sheet caching, and fail-closed
/// degradation.
pub struct LocalScoutEngine {
    config: IntelConfig,
    gpu_client: LocalGpuClient,
    slot_pool: Arc<GpuSlotPool>,
    vector_index: Option<Arc<dyn VectorIndex>>,
    embedding_provider: Option<Arc<dyn EmbeddingProvider>>,
    rerank_provider: Option<Arc<dyn RerankProvider>>,
    cache: Arc<VerifiedBriefCache>,
}

impl std::fmt::Debug for LocalScoutEngine {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("LocalScoutEngine")
            .field("gpu_configured", &self.gpu_client.has_llm())
            .field("slots_total", &self.slot_pool.slots_total())
            .field("slots_in_use", &self.slot_pool.slots_in_use())
            .field("cache_entries", &self.cache.len())
            .finish()
    }
}

impl LocalScoutEngine {
    /// Creates a new [`LocalScoutEngine`], validating that any configured GPU
    /// URLs (`llm_url`, `embed_url`) are strictly loopback-only (`127.0.0.1` / `localhost` / `::1`).
    pub fn new(config: IntelConfig) -> Result<Self, ScoutError> {
        let gpu_client = LocalGpuClient::from_urls(
            config.gpu.llm_url.as_deref(),
            config.gpu.embed_url.as_deref(),
        )?
        .with_max_output_tokens(config.gpu.effective_max_output_tokens());
        let slot_pool = GpuSlotPool::new(config.gpu.effective_max_slots());
        let http_embed: Option<Arc<HttpEmbeddingProvider>> = if gpu_client.has_embed() {
            Some(Arc::new(HttpEmbeddingProvider::new(gpu_client.clone())))
        } else {
            None
        };
        let embedding_provider = http_embed
            .as_ref()
            .map(|p| Arc::clone(p) as Arc<dyn EmbeddingProvider>);
        let rerank_provider = http_embed.map(|p| p as Arc<dyn RerankProvider>);

        Ok(Self {
            config,
            gpu_client,
            slot_pool,
            vector_index: None,
            embedding_provider,
            rerank_provider,
            cache: Arc::new(VerifiedBriefCache::new()),
        })
    }

    pub fn with_vector_index(mut self, index: Arc<dyn VectorIndex>) -> Self {
        self.vector_index = Some(index);
        self
    }

    pub fn with_embedding_provider(mut self, provider: Arc<dyn EmbeddingProvider>) -> Self {
        self.embedding_provider = Some(provider);
        self
    }

    pub fn with_rerank_provider(mut self, provider: Arc<dyn RerankProvider>) -> Self {
        self.rerank_provider = Some(provider);
        self
    }

    pub fn with_cache(mut self, cache: Arc<VerifiedBriefCache>) -> Self {
        self.cache = cache;
        self
    }

    pub fn with_slot_pool(mut self, slot_pool: Arc<GpuSlotPool>) -> Self {
        self.slot_pool = slot_pool;
        self
    }

    pub fn config(&self) -> &IntelConfig {
        &self.config
    }

    pub fn gpu_configured(&self) -> bool {
        self.gpu_client.has_llm()
    }

    pub fn slots_total(&self) -> usize {
        self.slot_pool.slots_total()
    }

    pub fn slots_in_use(&self) -> usize {
        self.slot_pool.slots_in_use()
    }

    pub fn slot_pool(&self) -> Arc<GpuSlotPool> {
        Arc::clone(&self.slot_pool)
    }

    pub fn cache(&self) -> Arc<VerifiedBriefCache> {
        Arc::clone(&self.cache)
    }

    /// Runs hybrid retrieval only (useful for PR-replay evaluation metrics).
    pub fn retrieve(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        question: &str,
        scope_glob: Option<&str>,
    ) -> Result<RetrievalBundle, ScoutError> {
        let deadline =
            Instant::now() + Duration::from_millis(self.config.gpu.effective_scout_timeout_ms());
        retrieve_hybrid(
            store,
            scope,
            &self.config,
            question,
            scope_glob,
            self.embedding_provider.as_deref(),
            self.vector_index.as_deref(),
            self.rerank_provider.as_deref(),
            deadline,
        )
        .map_err(|e| match e {
            crate::retrieval::RetrievalError::Store(s) => ScoutError::Store(s),
            crate::retrieval::RetrievalError::Http(h) => ScoutError::Http(h),
        })
    }

    /// Executes the full grounded scout flow with an explicit optional cache key.
    pub fn scout_with_cache_key(
        &self,
        store: &dyn IndexStore,
        verifier: &dyn DraftVerifier,
        scope: &WorktreeScope,
        params: &ScoutParams,
        cache_key: Option<&str>,
    ) -> Result<VerifiedBrief, ScoutError> {
        self.scout_with_bundle(store, verifier, scope, params, cache_key, None)
    }

    /// Executes the grounded scout flow, optionally reusing a precomputed
    /// [`RetrievalBundle`] (used by PR-replay eval to avoid double retrieval).
    pub fn scout_with_bundle(
        &self,
        store: &dyn IndexStore,
        verifier: &dyn DraftVerifier,
        scope: &WorktreeScope,
        params: &ScoutParams,
        cache_key: Option<&str>,
        precomputed_bundle: Option<RetrievalBundle>,
    ) -> Result<VerifiedBrief, ScoutError> {
        let max_tokens = params
            .max_tokens
            .unwrap_or(DEFAULT_SCOUT_MAX_TOKENS)
            .min(MAX_BUDGET_TOKENS);

        let effective_cache_key = cache_key.map(ToOwned::to_owned).unwrap_or_else(|| {
            format!(
                "{}::{}",
                params.scope.as_deref().unwrap_or("*"),
                params.question.trim()
            )
        });

        // 1. Check content-addressed verified brief cache first.
        if let Some(cached) = self.cache.get(scope, &effective_cache_key) {
            if cached.budget_tokens_used <= max_tokens {
                return Ok(cached);
            }
        }

        let timeout = Duration::from_millis(self.config.gpu.effective_scout_timeout_ms());
        let deadline = Instant::now() + timeout;

        // 2. Deterministic hybrid retrieval (FTS5 + optional vector + optional rerank),
        //    with all slices secret-redacted before any LLM exposure.
        let bundle = match precomputed_bundle {
            Some(b) => b,
            None => retrieve_hybrid(
                store,
                scope,
                &self.config,
                &params.question,
                params.scope.as_deref(),
                self.embedding_provider.as_deref(),
                self.vector_index.as_deref(),
                self.rerank_provider.as_deref(),
                deadline,
            )
            .map_err(|e| match e {
                crate::retrieval::RetrievalError::Store(s) => ScoutError::Store(s),
                crate::retrieval::RetrievalError::Http(h) => ScoutError::Http(h),
            })?,
        };

        // 3. Fail-closed immediately if GPU LLM is unconfigured.
        if !self.gpu_client.has_llm() {
            return Ok(build_partial_facts_brief(
                scope,
                &bundle,
                max_tokens,
                0,
                vec!["local GPU llm_url is not configured; returning verified deterministic facts only".to_string()],
            ));
        }

        // 4. Acquire concurrency slot without blocking; degrade immediately if saturated.
        let Some(_slot_guard) = self.slot_pool.try_acquire() else {
            return Ok(build_partial_facts_brief(
                scope,
                &bundle,
                max_tokens,
                0,
                vec![format!(
                    "local GPU scout slots saturated ({}/{}); degraded without blocking",
                    self.slot_pool.slots_in_use(),
                    self.slot_pool.slots_total()
                )],
            ));
        };

        // 5. Build byte-for-byte stable repo-map system prompt (shared KV prefix cache)
        //    and secret-redacted initial user evidence message.
        let key_files: Vec<String> = bundle
            .candidates
            .iter()
            .filter(|c| !c.path.is_empty())
            .map(|c| c.path.clone())
            .collect();
        let prefix = RepoMapPrefix::from_config(&self.config, key_files);
        let system_prompt = build_stable_system_prompt(&prefix);
        let user_prompt = build_initial_user_prompt(params, &bundle, max_tokens);
        let tools = scout_tool_definitions();

        let mut messages = vec![
            ChatMessage::system(system_prompt),
            ChatMessage::user(user_prompt),
        ];

        // 6. Bounded local tool loop (max 3 iterations).
        let mut draft_opt: Option<ScoutDraft> = None;
        for iter in 0..MAX_TOOL_ITERATIONS {
            if Instant::now() >= deadline {
                return Ok(build_partial_facts_brief(
                    scope,
                    &bundle,
                    max_tokens,
                    0,
                    vec!["scout wall-clock timeout reached before draft generation".to_string()],
                ));
            }

            trim_messages_to_input_budget(&mut messages, DEFAULT_MAX_INPUT_PROMPT_TOKENS);
            let resp = match self.gpu_client.chat_completions(
                messages.clone(),
                tools.clone(),
                max_tokens,
                deadline,
            ) {
                Ok(msg) => msg,
                Err(err) => {
                    return Ok(build_partial_facts_brief(
                        scope,
                        &bundle,
                        max_tokens,
                        0,
                        vec![format_gpu_failure_gap(&err)],
                    ));
                }
            };

            if !resp.tool_calls.is_empty() {
                messages.push(resp.clone());
                for tc in &resp.tool_calls {
                    let tool_out = execute_bounded_tool(store, scope, tc);
                    messages.push(ChatMessage::tool_result(
                        tc.id.clone(),
                        redact_secrets_str(&tool_out),
                    ));
                }
                if iter + 1 == MAX_TOOL_ITERATIONS {
                    messages.push(ChatMessage::user(format!(
                        "Tool iteration limit ({MAX_TOOL_ITERATIONS}) reached. Emit ONLY the final ScoutDraft JSON now (<= {max_tokens} tokens)."
                    )));
                }
                continue;
            }

            let content = resp.content.clone().unwrap_or_default();
            messages.push(resp);
            match parse_scout_draft(&content) {
                Ok(draft) => {
                    draft_opt = Some(draft);
                    break;
                }
                Err(parse_err) => {
                    // Treat malformed JSON as an initial draft error so the retry loop can repair it.
                    messages.push(ChatMessage::user(format!(
                        "Response was not valid ScoutDraft JSON ({parse_err}). Emit ONLY a single JSON object matching ScoutDraft."
                    )));
                    break;
                }
            }
        }

        // If tool loop ended without a parsed draft, do one bounded draft request if within deadline.
        if draft_opt.is_none() {
            if Instant::now() >= deadline {
                return Ok(build_partial_facts_brief(
                    scope,
                    &bundle,
                    max_tokens,
                    0,
                    vec!["scout wall-clock timeout reached after tool iterations".to_string()],
                ));
            }
            trim_messages_to_input_budget(&mut messages, DEFAULT_MAX_INPUT_PROMPT_TOKENS);
            match self.gpu_client.chat_completions(
                messages.clone(),
                Vec::new(),
                max_tokens,
                deadline,
            ) {
                Ok(msg) => {
                    let content = msg.content.clone().unwrap_or_default();
                    messages.push(msg);
                    if let Ok(draft) = parse_scout_draft(&content) {
                        draft_opt = Some(draft);
                    }
                }
                Err(err) => {
                    return Ok(build_partial_facts_brief(
                        scope,
                        &bundle,
                        max_tokens,
                        0,
                        vec![format_gpu_failure_gap(&err)],
                    ));
                }
            }
        }

        let Some(mut current_draft) = draft_opt else {
            return Ok(build_partial_facts_brief(
                scope,
                &bundle,
                max_tokens,
                0,
                vec!["local LLM did not emit a valid ScoutDraft JSON object".to_string()],
            ));
        };

        // 7. Mechanical Verifier Gate + bounded repair loop (max 2 retries).
        let mut retries_used: u8 = 0;
        let last_errors;
        loop {
            match verifier.verify(store, scope, &current_draft, max_tokens)? {
                VerificationOutcome::Verified(mut brief) => {
                    brief.retries_used = retries_used;
                    // Best-effort cache write (cache enforces verification independently).
                    let _ = self.cache.insert_verified(
                        store,
                        scope,
                        &self.config,
                        effective_cache_key,
                        brief.clone(),
                        max_tokens,
                    );
                    return Ok(brief);
                }
                VerificationOutcome::Rejected(errors) => {
                    if retries_used >= MAX_SCOUT_RETRIES || Instant::now() >= deadline {
                        last_errors = errors;
                        break;
                    }
                    retries_used = retries_used.saturating_add(1);
                    let repair_msg = build_repair_prompt(&errors, max_tokens);
                    messages.push(ChatMessage::user(repair_msg));

                    trim_messages_to_input_budget(&mut messages, DEFAULT_MAX_INPUT_PROMPT_TOKENS);
                    let resp = match self.gpu_client.chat_completions(
                        messages.clone(),
                        Vec::new(),
                        max_tokens,
                        deadline,
                    ) {
                        Ok(msg) => msg,
                        Err(err) => {
                            let mut gaps = vec![format_gpu_failure_gap(&err)];
                            gaps.push(format!(
                                "verification failed before repair retry {retries_used}: {}",
                                summarize_verification_errors(&errors)
                            ));
                            return Ok(build_partial_facts_brief(
                                scope,
                                &bundle,
                                max_tokens,
                                retries_used,
                                gaps,
                            ));
                        }
                    };
                    let content = resp.content.clone().unwrap_or_default();
                    messages.push(resp);
                    match parse_scout_draft(&content) {
                        Ok(repaired) => current_draft = repaired,
                        Err(parse_err) => {
                            return Ok(build_partial_facts_brief(
                                scope,
                                &bundle,
                                max_tokens,
                                retries_used,
                                vec![format!(
                                    "repair retry {retries_used} returned invalid JSON: {parse_err}"
                                )],
                            ));
                        }
                    }
                }
            }
        }

        // Fail-closed degradation: strip ALL unverified LLM prose and return
        // verified deterministic facts from IndexStore + explicit gaps[].
        let mut gaps = vec![format!(
            "mechanical verification failed after {retries_used} repair retries; unverified LLM prose stripped"
        )];
        if !last_errors.is_empty() {
            gaps.push(format!(
                "unresolved verifier errors: {}",
                summarize_verification_errors(&last_errors)
            ));
        }
        Ok(build_partial_facts_brief(
            scope,
            &bundle,
            max_tokens,
            retries_used,
            gaps,
        ))
    }
}

impl ScoutEngine for LocalScoutEngine {
    fn scout(
        &self,
        store: &dyn IndexStore,
        verifier: &dyn DraftVerifier,
        scope: &WorktreeScope,
        params: &ScoutParams,
    ) -> Result<VerifiedBrief, ScoutError> {
        self.scout_with_cache_key(store, verifier, scope, params, None)
    }
}

/// Top-level convenience handler for `intel-server` wiring.
pub fn handle_scout(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    params: &ScoutParams,
) -> Result<VerifiedBrief, ScoutError> {
    let engine = LocalScoutEngine::new(config.clone())?;
    let verifier = MechanicalVerifier::new(config.clone());
    engine.scout(store, &verifier, scope, params)
}

fn format_gpu_failure_gap(err: &HttpError) -> String {
    match err {
        HttpError::Timeout => {
            "local GPU sidecar timed out; returning verified deterministic facts only".to_string()
        }
        HttpError::HttpStatus { status, .. } => {
            format!("local GPU sidecar returned HTTP {status}; returning verified deterministic facts only")
        }
        other => {
            format!("local GPU sidecar unavailable ({other}); returning verified deterministic facts only")
        }
    }
}

fn summarize_verification_errors(errors: &[intel_proto::VerificationError]) -> String {
    errors
        .iter()
        .take(5)
        .map(|e| format!("{:?}({})", e.kind, e.item_ref))
        .collect::<Vec<_>>()
        .join(", ")
}

/// Builds the initial user message from the caller's question and secret-redacted
/// hybrid retrieval evidence.
fn build_initial_user_prompt(
    params: &ScoutParams,
    bundle: &RetrievalBundle,
    max_tokens: u32,
) -> String {
    let mut out = String::with_capacity(2048);
    out.push_str("QUESTION: ");
    out.push_str(&redact_secrets_str(&params.question));
    out.push('\n');
    if let Some(ref sc) = params.scope {
        out.push_str("SCOPE: ");
        out.push_str(&redact_secrets_str(sc));
        out.push('\n');
    }
    out.push_str(&format!(
        "MAX_TOKENS: {max_tokens}\n\nEVIDENCE_CANDIDATES:\n"
    ));

    for (idx, cand) in bundle.candidates.iter().take(12).enumerate() {
        let retired_tag = if cand.retired { " [RETIRED]" } else { "" };
        let snippet_preview: String = redact_secrets_str(&cand.snippet)
            .chars()
            .take(260)
            .collect();
        out.push_str(&format!(
            "[c{}] ({}{}) {}:{}-{} | {}\n{}\n\n",
            idx + 1,
            cand.source_kind,
            retired_tag,
            cand.path,
            cand.start_line,
            cand.end_line,
            redact_secrets_str(&cand.title),
            snippet_preview
        ));
    }

    if !bundle.edges.is_empty() {
        out.push_str("KNOWN_EDGES:\n");
        for edge in bundle.edges.iter().take(12) {
            out.push_str(&format!(
                "- {} --[{}]--> {} ({}:{})\n",
                edge.src, edge.kind, edge.dst, edge.file, edge.line
            ));
        }
        out.push('\n');
    }

    if !bundle.ledger_entries.is_empty() {
        out.push_str("KNOWN_LEDGER:\n");
        for rec in bundle.ledger_entries.iter().take(8) {
            out.push_str(&format!(
                "- {} [status={}, dead={}] {}\n",
                rec.id,
                rec.status,
                intel_verify::is_dead_ledger_record(rec),
                redact_secrets_str(&rec.title)
            ));
        }
        out.push('\n');
    }

    if !bundle.test_targets.is_empty() {
        out.push_str("KNOWN_TESTS:\n");
        for t in bundle.test_targets.iter().take(8) {
            out.push_str(&format!("- {t}\n"));
        }
        out.push('\n');
    }

    out.push_str("Respond with tool calls if more verification is needed, or emit ONLY the final ScoutDraft JSON.");
    out
}

/// Executes a bounded read-only `IndexStore` lookup tool requested by the local LLM.
fn execute_bounded_tool(store: &dyn IndexStore, scope: &WorktreeScope, call: &ToolCall) -> String {
    let args: Value = serde_json::from_str(&call.function.arguments).unwrap_or_else(|_| json!({}));
    let worktree_root = Path::new(&scope.worktree_dir);

    let result: Value = match call.function.name.as_str() {
        "find_symbols" => {
            let query = args.get("query").and_then(Value::as_str).unwrap_or("");
            let limit = args
                .get("limit")
                .and_then(Value::as_u64)
                .unwrap_or(10)
                .min(20) as usize;
            match store.find_symbols(scope, query, limit) {
                Ok(syms) => json!({"symbols": syms}),
                Err(err) => json!({"error": err.to_string()}),
            }
        }
        "symbols_in_file" => {
            let path = args.get("path").and_then(Value::as_str).unwrap_or("");
            match store.symbols_in_file(scope, path) {
                Ok(syms) => json!({"symbols": syms}),
                Err(err) => json!({"error": err.to_string()}),
            }
        }
        "edges_from" => {
            let src = args.get("src").and_then(Value::as_str).unwrap_or("");
            match store.edges_from(scope, src) {
                Ok(edges) => json!({"edges": edges}),
                Err(err) => json!({"error": err.to_string()}),
            }
        }
        "edges_to" => {
            let dst = args.get("dst").and_then(Value::as_str).unwrap_or("");
            match store.edges_to(scope, dst) {
                Ok(edges) => json!({"edges": edges}),
                Err(err) => json!({"error": err.to_string()}),
            }
        }
        "search_docs" => {
            let query = args.get("query").and_then(Value::as_str).unwrap_or("");
            let limit = args
                .get("limit")
                .and_then(Value::as_u64)
                .unwrap_or(8)
                .min(15) as usize;
            match store.search_docs(scope, query, limit) {
                Ok(docs) => json!({"docs": docs}),
                Err(err) => json!({"error": err.to_string()}),
            }
        }
        "ledger_entry" => {
            let id = args.get("id").and_then(Value::as_str).unwrap_or("");
            match store.ledger_entry(scope, id) {
                Ok(entry) => json!({"entry": entry}),
                Err(err) => json!({"error": err.to_string()}),
            }
        }
        "read_lines" => {
            let path = args.get("path").and_then(Value::as_str).unwrap_or("");
            let start = args
                .get("start_line")
                .and_then(Value::as_u64)
                .unwrap_or(1)
                .max(1) as u32;
            let end = args
                .get("end_line")
                .and_then(Value::as_u64)
                .unwrap_or(start as u64)
                .max(start as u64)
                .min((start as u64) + 40) as u32;
            match read_redacted_slice(store, scope, worktree_root, path, start, end) {
                Some(slice) => json!({"slice": slice}),
                None => json!({"error": format!("unable to read {path}:{start}-{end}")}),
            }
        }
        other => json!({"error": format!("unsupported read-only tool {other:?}")}),
    };

    let text = serde_json::to_string(&result).unwrap_or_else(|_| "{}".to_string());
    // Hard cap single tool output to keep prompt compact.
    if text.chars().count() > 2400 {
        let truncated: String = text.chars().take(2400).collect();
        format!("{truncated}…")
    } else {
        text
    }
}

/// Parses a [`ScoutDraft`] from raw LLM output (accepting raw JSON, fenced
/// ` ```json ... ``` ` blocks, or a JSON object embedded in text).
pub fn parse_scout_draft(raw: &str) -> Result<ScoutDraft, serde_json::Error> {
    let trimmed = raw.trim();
    if let Ok(draft) = serde_json::from_str::<ScoutDraft>(trimmed) {
        return Ok(draft);
    }
    if let Some(fenced) = extract_fenced_json(trimmed) {
        if let Ok(draft) = serde_json::from_str::<ScoutDraft>(fenced) {
            return Ok(draft);
        }
    }
    if let (Some(start), Some(end)) = (trimmed.find('{'), trimmed.rfind('}')) {
        if start < end {
            return serde_json::from_str::<ScoutDraft>(&trimmed[start..=end]);
        }
    }
    serde_json::from_str::<ScoutDraft>(trimmed)
}

fn extract_fenced_json(text: &str) -> Option<&str> {
    let start_marker = text.find("```")?;
    let after = &text[start_marker + 3..];
    let newline = after.find('\n')?;
    let body = &after[newline + 1..];
    let end_marker = body.find("```")?;
    Some(body[..end_marker].trim())
}

/// Builds a fail-closed `partial_facts_only` [`VerifiedBrief`] containing ZERO
/// unverified LLM prose (`claims: []`), only deterministically verified facts
/// from `IndexStore` + the live worktree, explicit `gaps[]`, and bounded to
/// `max_tokens`.
pub fn build_partial_facts_brief(
    scope: &WorktreeScope,
    bundle: &RetrievalBundle,
    max_tokens: u32,
    retries_used: u8,
    mut gaps: Vec<String>,
) -> VerifiedBrief {
    let worktree_root = Path::new(&scope.worktree_dir);
    let mut retired_warnings: BTreeSet<String> = bundle.retired_warnings.iter().cloned().collect();
    let mut verified_citations: Vec<VerifiedCitation> = Vec::new();
    let mut seen_paths: HashSet<(String, u32, u32)> = HashSet::new();

    for cand in &bundle.candidates {
        if cand.path.is_empty() {
            continue;
        }
        let norm_path = normalize_rel_path(&cand.path);
        if !seen_paths.insert((norm_path.clone(), cand.start_line, cand.end_line)) {
            continue;
        }
        if let Some((start_line, end_line, anchor, snippet)) =
            verify_live_anchor(worktree_root, &norm_path, cand.start_line, cand.end_line)
        {
            if cand.retired {
                retired_warnings.insert(format!(
                    "citation references retired documentation {norm_path}"
                ));
            }
            let id = format!("f{}", verified_citations.len() + 1);
            verified_citations.push(VerifiedCitation {
                id,
                path: norm_path,
                start_line,
                end_line,
                anchor,
                snippet: Some(snippet),
                retired: cand.retired,
            });
            if verified_citations.len() >= 8 {
                break;
            }
        }
    }

    for note in &bundle.notes {
        gaps.push(redact_secrets_str(note));
    }
    if verified_citations.is_empty()
        && bundle.edges.is_empty()
        && bundle.ledger_entries.is_empty()
        && bundle.test_targets.is_empty()
    {
        gaps.push("no matching indexed facts found in IndexStore for this query".to_string());
    }

    let mut brief = VerifiedBrief {
        status: ResponseStatus::PartialFactsOnly,
        claims: Vec::new(), // Fail-closed: NEVER include unverified LLM prose.
        citations: verified_citations,
        edges: bundle.edges.iter().take(10).cloned().collect(),
        ledger_entries: bundle.ledger_entries.iter().take(6).cloned().collect(),
        test_targets: bundle.test_targets.iter().take(8).cloned().collect(),
        budget_tokens_used: 0,
        retired_warnings: retired_warnings.into_iter().collect(),
        gaps: gaps.into_iter().map(|g| redact_secrets_str(&g)).collect(),
        retries_used,
    };

    trim_partial_brief_to_budget(&mut brief, max_tokens.min(MAX_BUDGET_TOKENS));
    brief
}

fn verify_live_anchor(
    worktree_root: &Path,
    norm_path: &str,
    start_line: u32,
    end_line: u32,
) -> Option<(u32, u32, String, String)> {
    let resolved = resolve_worktree_path(worktree_root, norm_path)?;
    let content = fs::read_to_string(resolved).ok()?;
    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();
    if lines.is_empty() {
        return None;
    }
    let line_count = u32::try_from(lines.len()).unwrap_or(u32::MAX);
    let s = start_line.clamp(1, line_count);
    let e = end_line.clamp(s, line_count).min(s.saturating_add(12));
    let slice = lines[(s - 1) as usize..e as usize].join("\n");
    let redacted = redact_secrets_str(&slice);
    let anchor = lines[(s - 1) as usize..e as usize]
        .iter()
        .map(|l| l.trim())
        .find(|l| !l.is_empty())
        .map(redact_secrets_str)
        .filter(|a| !a.is_empty())?;
    let snippet: String = redacted.chars().take(180).collect();
    Some((s, e, anchor, snippet))
}

fn trim_partial_brief_to_budget(brief: &mut VerifiedBrief, cap: u32) {
    let measure = |b: &VerifiedBrief| -> u32 {
        estimate_tokens(&serde_json::to_string(b).unwrap_or_default())
    };
    if measure(brief) <= cap {
        brief.budget_tokens_used = measure(brief);
        return;
    }
    for cit in &mut brief.citations {
        cit.snippet = None;
    }
    while measure(brief) > cap && !brief.edges.is_empty() {
        brief.edges.pop();
    }
    while measure(brief) > cap && brief.citations.len() > 1 {
        brief.citations.pop();
    }
    while measure(brief) > cap && !brief.ledger_entries.is_empty() {
        brief.ledger_entries.pop();
    }
    while measure(brief) > cap && !brief.test_targets.is_empty() {
        brief.test_targets.pop();
    }
    brief.budget_tokens_used = measure(brief);
}
