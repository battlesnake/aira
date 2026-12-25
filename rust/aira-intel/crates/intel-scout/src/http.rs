//! Loopback-only OpenAI-compatible HTTP/1.1 client and concurrency slot pool
//! for local GPU sidecars (`llama-server` / `vLLM`).
//!
//! Enforces the zero-network invariant: any URL whose host is not strictly
//! `127.0.0.1`, `localhost`, or `::1` is rejected before any socket is created.

use std::io::{Read, Write};
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr, TcpStream};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use intel_proto::{
    GpuConfig, DEFAULT_MAX_OUTPUT_TOKENS, ENV_AIRA_INTEL_EMBED_MODEL, ENV_AIRA_INTEL_LLM_MODEL,
};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use thiserror::Error;

/// Maximum response body accepted from a local GPU sidecar (4 MiB).
const MAX_HTTP_BODY_BYTES: usize = 4 * 1024 * 1024;
/// Maximum HTTP response header block size (64 KiB).
const MAX_HTTP_HEADER_BYTES: usize = 64 * 1024;

#[derive(Debug, Error)]
pub enum HttpError {
    #[error("non-loopback URL rejected (zero-network invariant): {0}")]
    NonLoopbackUrl(String),
    #[error("invalid URL: {0}")]
    InvalidUrl(String),
    #[error("local GPU request timed out")]
    Timeout,
    #[error("local GPU HTTP status {status}: {body_excerpt}")]
    HttpStatus { status: u16, body_excerpt: String },
    #[error("malformed HTTP response: {0}")]
    MalformedResponse(String),
    #[error("JSON error: {0}")]
    Json(#[from] serde_json::Error),
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
}

/// Validated localhost-only HTTP endpoint (`http://127.0.0.1:port/base`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LoopbackEndpoint {
    pub host: String,
    pub port: u16,
    pub base_path: String,
    addrs: Vec<SocketAddr>,
}

impl LoopbackEndpoint {
    /// Parses and validates a loopback HTTP URL.
    ///
    /// Rejects non-`http://` schemes, userinfo (`user:pass@`), non-loopback hosts,
    /// control characters, and invalid ports.
    pub fn parse(raw: &str) -> Result<Self, HttpError> {
        let trimmed = raw.trim();
        if trimmed.is_empty()
            || trimmed.bytes().any(|b| b < 0x20 || b == 0x7f)
            || trimmed.contains(' ')
        {
            return Err(HttpError::InvalidUrl(raw.to_string()));
        }

        // Explicitly reject https:// to remote hosts (and non-http schemes) with clear error.
        let rest = if let Some(r) = trimmed.strip_prefix("http://") {
            r
        } else if let Some(r) = trimmed.strip_prefix("https://") {
            // Check host so non-loopback https URLs report NonLoopbackUrl clearly.
            let authority = r.split('/').next().unwrap_or("");
            if !authority_is_loopback(authority) {
                return Err(HttpError::NonLoopbackUrl(raw.to_string()));
            }
            return Err(HttpError::InvalidUrl(format!(
                "local GPU sidecar must use plain loopback http:// (got {raw:?})"
            )));
        } else {
            return Err(HttpError::NonLoopbackUrl(raw.to_string()));
        };

        let (authority, path_part) = match rest.find('/') {
            Some(idx) => (&rest[..idx], &rest[idx..]),
            None => (rest, ""),
        };

        if authority.is_empty() || authority.contains('@') {
            return Err(HttpError::NonLoopbackUrl(raw.to_string()));
        }

        let (host, port_str) = if let Some(after_bracket) = authority.strip_prefix('[') {
            let Some(end_bracket) = after_bracket.find(']') else {
                return Err(HttpError::InvalidUrl(raw.to_string()));
            };
            let h = &after_bracket[..end_bracket];
            let rem = &after_bracket[end_bracket + 1..];
            let port = match rem {
                "" => None,
                s if s.starts_with(':') => Some(&s[1..]),
                _ => return Err(HttpError::InvalidUrl(raw.to_string())),
            };
            (h, port)
        } else {
            match authority.rsplit_once(':') {
                Some((h, p)) => (h, Some(p)),
                None => (authority, None),
            }
        };

        let port: u16 = match port_str {
            Some(p) => p
                .parse::<u16>()
                .map_err(|_| HttpError::InvalidUrl(raw.to_string()))?,
            None => 80,
        };
        if port == 0 {
            return Err(HttpError::InvalidUrl(raw.to_string()));
        }

        let host_lower = host.to_ascii_lowercase();
        let addrs = match host_lower.as_str() {
            "127.0.0.1" => vec![SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), port)],
            "::1" => vec![SocketAddr::new(IpAddr::V6(Ipv6Addr::LOCALHOST), port)],
            "localhost" => vec![
                SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), port),
                SocketAddr::new(IpAddr::V6(Ipv6Addr::LOCALHOST), port),
            ],
            _ => return Err(HttpError::NonLoopbackUrl(raw.to_string())),
        };

        let base_path = path_part.trim_end_matches('/').to_string();
        Ok(Self {
            host: host_lower,
            port,
            base_path,
            addrs,
        })
    }

    pub fn host_header(&self) -> String {
        if self.host == "::1" {
            format!("[::1]:{}", self.port)
        } else {
            format!("{}:{}", self.host, self.port)
        }
    }

    pub fn full_path(&self, suffix: &str) -> String {
        let suffix = suffix.trim_start_matches('/');
        if self.base_path.is_empty() {
            format!("/{suffix}")
        } else {
            format!("{}/{suffix}", self.base_path)
        }
    }

    /// Sends a JSON HTTP/1.1 POST request strictly within `deadline`.
    pub fn post_json<Req: Serialize, Resp: for<'de> Deserialize<'de>>(
        &self,
        suffix: &str,
        body: &Req,
        deadline: Instant,
    ) -> Result<Resp, HttpError> {
        let payload = serde_json::to_vec(body)?;
        let raw_resp = self.post_raw(suffix, &payload, deadline)?;
        let parsed: Resp = serde_json::from_slice(&raw_resp)?;
        Ok(parsed)
    }

    /// Sends a JSON HTTP/1.1 GET request strictly within `deadline`.
    pub fn get_json<Resp: for<'de> Deserialize<'de>>(
        &self,
        suffix: &str,
        deadline: Instant,
    ) -> Result<Resp, HttpError> {
        let raw_resp = self.get_raw(&self.full_path(suffix), deadline)?;
        let parsed: Resp = serde_json::from_slice(&raw_resp)?;
        Ok(parsed)
    }

    /// Probes loopback reachability within `timeout` by checking `GET <base>/models`
    /// first (OpenAI-compatible `llama-server` / `ollama`) and falling back to
    /// `GET /health` at the host root. Returns `Ok(Some(model_id))` when `/models`
    /// advertises a model, `Ok(None)` when reachable without model metadata, or `Err`
    /// when unreachable.
    pub fn probe_reachable(&self, timeout: Duration) -> Result<Option<String>, HttpError> {
        let deadline = Instant::now() + timeout;
        match self.get_raw(&self.full_path("models"), deadline) {
            Ok(bytes) => {
                let model = serde_json::from_slice::<ModelsResponse>(&bytes)
                    .ok()
                    .and_then(|r| r.first_model_id());
                return Ok(model);
            }
            Err(HttpError::HttpStatus { .. }) => {
                // Server responded to /models with non-2xx (e.g. 404); try /health.
            }
            Err(err) => return Err(err),
        }

        let _ = self.get_raw("/health", deadline)?;
        Ok(None)
    }

    fn get_raw(&self, path: &str, deadline: Instant) -> Result<Vec<u8>, HttpError> {
        let mut stream = self.connect_within(deadline)?;
        let req_head = format!(
            "GET {path} HTTP/1.1\r\nHost: {}\r\nAccept: application/json\r\nConnection: close\r\n\r\n",
            self.host_header()
        );
        let write_rem = remaining_or_timeout(deadline)?;
        stream.set_write_timeout(Some(write_rem))?;
        stream
            .write_all(req_head.as_bytes())
            .map_err(map_timeout_io)?;
        stream.flush().map_err(map_timeout_io)?;
        read_http_response(&mut stream, deadline)
    }

    fn post_raw(
        &self,
        suffix: &str,
        payload: &[u8],
        deadline: Instant,
    ) -> Result<Vec<u8>, HttpError> {
        let mut stream = self.connect_within(deadline)?;
        let path = self.full_path(suffix);
        let req_head = format!(
            "POST {path} HTTP/1.1\r\nHost: {}\r\nContent-Type: application/json\r\nAccept: application/json\r\nConnection: close\r\nContent-Length: {}\r\n\r\n",
            self.host_header(),
            payload.len()
        );

        let write_rem = remaining_or_timeout(deadline)?;
        stream.set_write_timeout(Some(write_rem))?;
        stream
            .write_all(req_head.as_bytes())
            .map_err(map_timeout_io)?;
        stream.write_all(payload).map_err(map_timeout_io)?;
        stream.flush().map_err(map_timeout_io)?;

        read_http_response(&mut stream, deadline)
    }

    fn connect_within(&self, deadline: Instant) -> Result<TcpStream, HttpError> {
        let mut last_err: Option<std::io::Error> = None;
        for addr in &self.addrs {
            let rem = remaining_or_timeout(deadline)?;
            match TcpStream::connect_timeout(addr, rem) {
                Ok(stream) => return Ok(stream),
                Err(err) => {
                    if matches!(
                        err.kind(),
                        std::io::ErrorKind::TimedOut | std::io::ErrorKind::WouldBlock
                    ) {
                        return Err(HttpError::Timeout);
                    }
                    last_err = Some(err);
                }
            }
        }
        Err(HttpError::Io(last_err.unwrap_or_else(|| {
            std::io::Error::new(
                std::io::ErrorKind::ConnectionRefused,
                "failed to connect to loopback endpoint",
            )
        })))
    }
}

fn authority_is_loopback(authority: &str) -> bool {
    if authority.is_empty() || authority.contains('@') {
        return false;
    }
    let host = if let Some(after) = authority.strip_prefix('[') {
        after.split(']').next().unwrap_or("")
    } else {
        authority.split(':').next().unwrap_or("")
    };
    matches!(
        host.to_ascii_lowercase().as_str(),
        "127.0.0.1" | "localhost" | "::1"
    )
}

fn remaining_or_timeout(deadline: Instant) -> Result<Duration, HttpError> {
    let now = Instant::now();
    if now >= deadline {
        return Err(HttpError::Timeout);
    }
    Ok(deadline.saturating_duration_since(now))
}

fn map_timeout_io(err: std::io::Error) -> HttpError {
    if matches!(
        err.kind(),
        std::io::ErrorKind::TimedOut | std::io::ErrorKind::WouldBlock
    ) {
        HttpError::Timeout
    } else {
        HttpError::Io(err)
    }
}

fn read_http_response(stream: &mut TcpStream, deadline: Instant) -> Result<Vec<u8>, HttpError> {
    let mut raw = Vec::with_capacity(4096);
    let mut buf = [0u8; 4096];
    let mut header_end: Option<usize> = None;
    let mut content_length: Option<usize> = None;
    let mut is_chunked = false;
    let mut status_code: u16 = 0;

    loop {
        let rem = remaining_or_timeout(deadline)?;
        // Cap individual read timeout to remaining deadline so slow servers cannot stall.
        stream.set_read_timeout(Some(rem.min(Duration::from_millis(500))))?;
        match stream.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => {
                raw.extend_from_slice(&buf[..n]);
                if header_end.is_none() {
                    if let Some(pos) = find_header_end(&raw) {
                        header_end = Some(pos);
                        let (code, cl, chunked) = parse_response_headers(&raw[..pos])?;
                        status_code = code;
                        content_length = cl;
                        is_chunked = chunked;
                        if let Some(cl) = content_length {
                            if cl > MAX_HTTP_BODY_BYTES {
                                return Err(HttpError::MalformedResponse(
                                    "response body exceeds 4 MiB limit".to_string(),
                                ));
                            }
                        }
                    } else if raw.len() > MAX_HTTP_HEADER_BYTES {
                        return Err(HttpError::MalformedResponse(
                            "response headers exceed 64 KiB limit".to_string(),
                        ));
                    }
                }
                if let Some(hend) = header_end {
                    let body_len = raw.len().saturating_sub(hend);
                    if body_len > MAX_HTTP_BODY_BYTES {
                        return Err(HttpError::MalformedResponse(
                            "response body exceeds 4 MiB limit".to_string(),
                        ));
                    }
                    if let Some(cl) = content_length {
                        if body_len >= cl {
                            break;
                        }
                    }
                }
            }
            Err(err)
                if matches!(
                    err.kind(),
                    std::io::ErrorKind::TimedOut | std::io::ErrorKind::WouldBlock
                ) =>
            {
                if Instant::now() >= deadline {
                    return Err(HttpError::Timeout);
                }
                continue;
            }
            Err(err) if err.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(err) => return Err(HttpError::Io(err)),
        }
    }

    let Some(hend) = header_end else {
        return Err(HttpError::MalformedResponse(
            "connection closed before HTTP headers completed".to_string(),
        ));
    };

    let body_bytes = if is_chunked {
        decode_chunked(&raw[hend..])?
    } else if let Some(cl) = content_length {
        if raw.len().saturating_sub(hend) < cl {
            return Err(HttpError::MalformedResponse(
                "truncated HTTP response body".to_string(),
            ));
        }
        raw[hend..hend + cl].to_vec()
    } else {
        raw[hend..].to_vec()
    };

    if !(200..300).contains(&status_code) {
        let excerpt: String = String::from_utf8_lossy(&body_bytes)
            .chars()
            .take(240)
            .collect();
        return Err(HttpError::HttpStatus {
            status: status_code,
            body_excerpt: excerpt,
        });
    }

    Ok(body_bytes)
}

fn find_header_end(buf: &[u8]) -> Option<usize> {
    buf.windows(4)
        .position(|w| w == b"\r\n\r\n")
        .map(|pos| pos + 4)
}

fn parse_response_headers(header_bytes: &[u8]) -> Result<(u16, Option<usize>, bool), HttpError> {
    let text = std::str::from_utf8(header_bytes)
        .map_err(|_| HttpError::MalformedResponse("non-UTF-8 HTTP headers".to_string()))?;
    let mut lines = text.split("\r\n");
    let status_line = lines
        .next()
        .ok_or_else(|| HttpError::MalformedResponse("missing HTTP status line".to_string()))?;
    let mut parts = status_line.split_whitespace();
    let proto = parts.next().unwrap_or("");
    if !proto.starts_with("HTTP/") {
        return Err(HttpError::MalformedResponse(format!(
            "invalid status line {status_line:?}"
        )));
    }
    let code: u16 = parts.next().and_then(|s| s.parse().ok()).ok_or_else(|| {
        HttpError::MalformedResponse(format!("invalid status code in {status_line:?}"))
    })?;

    let mut content_length = None;
    let mut is_chunked = false;
    for line in lines {
        if line.is_empty() {
            continue;
        }
        if let Some((name, val)) = line.split_once(':') {
            let name_lower = name.trim().to_ascii_lowercase();
            let val_trimmed = val.trim();
            if name_lower == "content-length" {
                content_length = val_trimmed.parse::<usize>().ok();
            } else if name_lower == "transfer-encoding"
                && val_trimmed.to_ascii_lowercase().contains("chunked")
            {
                is_chunked = true;
            }
        }
    }
    Ok((code, content_length, is_chunked))
}

fn decode_chunked(mut input: &[u8]) -> Result<Vec<u8>, HttpError> {
    let mut out = Vec::new();
    loop {
        let Some(crlf) = input.windows(2).position(|w| w == b"\r\n") else {
            return Err(HttpError::MalformedResponse(
                "incomplete chunked size line".to_string(),
            ));
        };
        let size_line = std::str::from_utf8(&input[..crlf])
            .map_err(|_| HttpError::MalformedResponse("invalid chunk size".to_string()))?;
        let hex_part = size_line.split(';').next().unwrap_or("").trim();
        let chunk_len = usize::from_str_radix(hex_part, 16)
            .map_err(|_| HttpError::MalformedResponse(format!("bad chunk size {hex_part:?}")))?;
        input = &input[crlf + 2..];
        if chunk_len == 0 {
            break;
        }
        if out.len().saturating_add(chunk_len) > MAX_HTTP_BODY_BYTES {
            return Err(HttpError::MalformedResponse(
                "chunked response exceeds 4 MiB limit".to_string(),
            ));
        }
        if input.len() < chunk_len + 2 {
            return Err(HttpError::MalformedResponse(
                "truncated chunk payload".to_string(),
            ));
        }
        out.extend_from_slice(&input[..chunk_len]);
        input = &input[chunk_len + 2..];
    }
    Ok(out)
}

// ---------------------------------------------------------------------------
// Non-blocking Concurrency Slot Semaphore
// ---------------------------------------------------------------------------

/// Non-blocking slot semaphore enforcing `intel.gpu.max_slots`.
/// When all slots are in use, `try_acquire()` returns `None` immediately so
/// callers degrade to `partial_facts_only` without queueing or blocking.
#[derive(Debug)]
pub struct GpuSlotPool {
    max_slots: usize,
    in_use: AtomicUsize,
}

impl GpuSlotPool {
    pub fn new(max_slots: usize) -> Arc<Self> {
        Arc::new(Self {
            max_slots: max_slots.max(1),
            in_use: AtomicUsize::new(0),
        })
    }

    pub fn slots_total(&self) -> usize {
        self.max_slots
    }

    pub fn slots_in_use(&self) -> usize {
        self.in_use.load(Ordering::Acquire)
    }

    pub fn try_acquire(self: &Arc<Self>) -> Option<SlotGuard> {
        let mut current = self.in_use.load(Ordering::Acquire);
        loop {
            if current >= self.max_slots {
                return None;
            }
            match self.in_use.compare_exchange_weak(
                current,
                current + 1,
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => {
                    return Some(SlotGuard {
                        pool: Arc::clone(self),
                    });
                }
                Err(actual) => current = actual,
            }
        }
    }
}

#[derive(Debug)]
pub struct SlotGuard {
    pool: Arc<GpuSlotPool>,
}

impl Drop for SlotGuard {
    fn drop(&mut self) {
        self.pool.in_use.fetch_sub(1, Ordering::AcqRel);
    }
}

// ---------------------------------------------------------------------------
// OpenAI-Compatible Local GPU Sidecar DTOs & Client
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ChatMessage {
    pub role: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub content: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tool_calls: Vec<ToolCall>,
}

impl ChatMessage {
    pub fn system(content: impl Into<String>) -> Self {
        Self {
            role: "system".to_string(),
            content: Some(content.into()),
            tool_call_id: None,
            tool_calls: Vec::new(),
        }
    }

    pub fn user(content: impl Into<String>) -> Self {
        Self {
            role: "user".to_string(),
            content: Some(content.into()),
            tool_call_id: None,
            tool_calls: Vec::new(),
        }
    }

    pub fn assistant(content: impl Into<String>) -> Self {
        Self {
            role: "assistant".to_string(),
            content: Some(content.into()),
            tool_call_id: None,
            tool_calls: Vec::new(),
        }
    }

    pub fn tool_result(tool_call_id: impl Into<String>, content: impl Into<String>) -> Self {
        Self {
            role: "tool".to_string(),
            content: Some(content.into()),
            tool_call_id: Some(tool_call_id.into()),
            tool_calls: Vec::new(),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ToolCall {
    pub id: String,
    #[serde(rename = "type", default = "default_tool_type")]
    pub call_type: String,
    pub function: ToolCallFunction,
}

fn default_tool_type() -> String {
    "function".to_string()
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ToolCallFunction {
    pub name: String,
    pub arguments: String,
}

#[derive(Debug, Clone, Serialize)]
pub struct ChatCompletionsRequest {
    pub model: String,
    pub messages: Vec<ChatMessage>,
    pub temperature: f32,
    pub max_tokens: u32,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub tools: Vec<Value>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ChatCompletionsResponse {
    #[serde(default)]
    pub choices: Vec<ChatChoice>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ChatChoice {
    pub message: ChatMessage,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ModelsResponse {
    #[serde(default)]
    pub data: Vec<ModelEntry>,
}

impl ModelsResponse {
    pub fn first_model_id(&self) -> Option<String> {
        self.data
            .iter()
            .map(|m| m.id.trim())
            .find(|id| !id.is_empty())
            .map(ToOwned::to_owned)
    }
}

#[derive(Debug, Clone, Deserialize)]
pub struct ModelEntry {
    pub id: String,
}

#[derive(Debug, Clone, Serialize)]
pub struct EmbeddingsRequest {
    pub model: String,
    pub input: Vec<String>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct EmbeddingsResponse {
    #[serde(default)]
    pub data: Vec<EmbeddingDatum>,
    #[serde(default)]
    pub model: Option<String>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct EmbeddingDatum {
    #[serde(default)]
    pub index: usize,
    pub embedding: Vec<f32>,
}

#[derive(Debug, Clone, Serialize)]
pub struct RerankRequest {
    pub model: String,
    pub query: String,
    pub documents: Vec<String>,
    pub top_n: usize,
}

#[derive(Debug, Clone, Deserialize)]
pub struct RerankResponse {
    #[serde(default)]
    pub results: Vec<RerankResultItem>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct RerankResultItem {
    pub index: usize,
    pub relevance_score: f32,
}

/// Localhost-only OpenAI-compatible GPU sidecar client.
#[derive(Debug, Clone)]
pub struct LocalGpuClient {
    pub llm: Option<LoopbackEndpoint>,
    pub embed: Option<LoopbackEndpoint>,
    pub llm_model: String,
    pub embed_model: String,
    pub rerank_model: String,
    pub max_output_tokens: u32,
}

impl LocalGpuClient {
    pub fn from_urls(llm_url: Option<&str>, embed_url: Option<&str>) -> Result<Self, HttpError> {
        let llm = match llm_url {
            Some(u) if !u.trim().is_empty() => Some(LoopbackEndpoint::parse(u)?),
            _ => None,
        };
        let embed = match embed_url {
            Some(u) if !u.trim().is_empty() => Some(LoopbackEndpoint::parse(u)?),
            _ => None,
        };
        let env_embed_model = std::env::var(ENV_AIRA_INTEL_EMBED_MODEL)
            .ok()
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty());
        let env_llm_model = std::env::var(ENV_AIRA_INTEL_LLM_MODEL)
            .ok()
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty());
        Ok(Self {
            llm,
            embed,
            llm_model: env_llm_model.unwrap_or_else(|| "local-scout".to_string()),
            embed_model: env_embed_model.unwrap_or_else(|| "default".to_string()),
            rerank_model: "local-rerank".to_string(),
            max_output_tokens: DEFAULT_MAX_OUTPUT_TOKENS,
        })
    }

    /// Constructs a loopback-validated [`LocalGpuClient`] strictly from [`GpuConfig`],
    /// propagating any `llm_model`, `embed_model`, and `max_output_tokens` without
    /// reading process-global environment variables directly.
    pub fn from_gpu_config(gpu: &GpuConfig) -> Result<Self, HttpError> {
        let llm = match gpu.llm_url.as_deref() {
            Some(u) if !u.trim().is_empty() => Some(LoopbackEndpoint::parse(u)?),
            _ => None,
        };
        let embed = match gpu.embed_url.as_deref() {
            Some(u) if !u.trim().is_empty() => Some(LoopbackEndpoint::parse(u)?),
            _ => None,
        };
        let llm_model = gpu
            .llm_model
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or("local-scout")
            .to_string();
        let embed_model = gpu
            .embed_model
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or("default")
            .to_string();
        Ok(Self {
            llm,
            embed,
            llm_model,
            embed_model,
            rerank_model: "local-rerank".to_string(),
            max_output_tokens: gpu.effective_max_output_tokens(),
        })
    }

    pub fn with_llm_model(mut self, model: impl Into<String>) -> Self {
        let m = model.into();
        if !m.trim().is_empty() {
            self.llm_model = m.trim().to_string();
        }
        self
    }

    pub fn llm_model(&self) -> &str {
        &self.llm_model
    }

    pub fn with_embed_model(mut self, model: impl Into<String>) -> Self {
        let m = model.into();
        if !m.trim().is_empty() {
            self.embed_model = m.trim().to_string();
        }
        self
    }

    pub fn embed_model(&self) -> &str {
        &self.embed_model
    }

    pub fn with_max_output_tokens(mut self, max_output_tokens: u32) -> Self {
        self.max_output_tokens = max_output_tokens.max(1);
        self
    }

    pub fn has_llm(&self) -> bool {
        self.llm.is_some()
    }

    pub fn has_embed(&self) -> bool {
        self.embed.is_some()
    }

    /// Resolves the effective embedding model name for `embed_url`:
    /// - If `embed_model` is explicitly configured (not `"default"`), returns it directly
    ///   after verifying `/models` or `/health` reachability if requested, or uses `/models`
    ///   auto-discovery when `embed_model == "default"`.
    /// - Works seamlessly with both `llama-server` and `ollama` OpenAI-compatible `/v1/models`.
    /// - Fails immediately on TCP/timeout errors so callers can surface `U_INTEL_UNAVAILABLE`.
    pub fn resolve_embed_model(&self, deadline: Instant) -> Result<String, HttpError> {
        let endpoint = self
            .embed
            .as_ref()
            .ok_or_else(|| HttpError::InvalidUrl("embed_url is not configured".to_string()))?;

        if self.embed_model != "default" {
            // Verify reachability without failing on 404 from minimal mock servers.
            match endpoint.get_raw(&endpoint.full_path("models"), deadline) {
                Ok(_) | Err(HttpError::HttpStatus { .. }) => {}
                Err(err) => return Err(err),
            }
            return Ok(self.embed_model.clone());
        }

        match endpoint.get_raw(&endpoint.full_path("models"), deadline) {
            Ok(bytes) => {
                let discovered = serde_json::from_slice::<ModelsResponse>(&bytes)
                    .ok()
                    .and_then(|r| r.first_model_id())
                    .unwrap_or_else(|| "default".to_string());
                Ok(discovered)
            }
            Err(HttpError::HttpStatus { .. }) => Ok("default".to_string()),
            Err(err) => Err(err),
        }
    }

    pub fn chat_completions(
        &self,
        messages: Vec<ChatMessage>,
        tools: Vec<Value>,
        max_tokens: u32,
        deadline: Instant,
    ) -> Result<ChatMessage, HttpError> {
        let endpoint = self
            .llm
            .as_ref()
            .ok_or_else(|| HttpError::InvalidUrl("llm_url is not configured".to_string()))?;
        let effective_max_tokens = max_tokens.clamp(1, self.max_output_tokens.max(1));
        let req = ChatCompletionsRequest {
            model: self.llm_model.clone(),
            messages,
            temperature: 0.0,
            max_tokens: effective_max_tokens,
            tools,
        };
        let resp: ChatCompletionsResponse =
            endpoint.post_json("chat/completions", &req, deadline)?;
        resp.choices
            .into_iter()
            .next()
            .map(|c| c.message)
            .ok_or_else(|| {
                HttpError::MalformedResponse("chat/completions returned empty choices".to_string())
            })
    }

    pub fn embeddings(
        &self,
        inputs: &[String],
        deadline: Instant,
    ) -> Result<Vec<Vec<f32>>, HttpError> {
        let (vecs, _) = self.embeddings_with_model(&self.embed_model, inputs, deadline)?;
        Ok(vecs)
    }

    /// Calls `POST <embed_url>/embeddings` with an explicit `model` name and returns
    /// `(ordered_vectors, effective_model_name)`.
    pub fn embeddings_with_model(
        &self,
        model: &str,
        inputs: &[String],
        deadline: Instant,
    ) -> Result<(Vec<Vec<f32>>, String), HttpError> {
        let endpoint = self
            .embed
            .as_ref()
            .ok_or_else(|| HttpError::InvalidUrl("embed_url is not configured".to_string()))?;
        if inputs.is_empty() {
            return Ok((Vec::new(), model.to_string()));
        }
        let req = EmbeddingsRequest {
            model: model.to_string(),
            input: inputs.to_vec(),
        };
        let mut resp: EmbeddingsResponse = endpoint.post_json("embeddings", &req, deadline)?;
        resp.data.sort_by_key(|d| d.index);
        if resp.data.len() != inputs.len() {
            return Err(HttpError::MalformedResponse(format!(
                "embeddings response count mismatch: expected {}, got {}",
                inputs.len(),
                resp.data.len()
            )));
        }
        let effective_model = resp
            .model
            .filter(|m| !m.trim().is_empty())
            .unwrap_or_else(|| model.to_string());
        Ok((
            resp.data.into_iter().map(|d| d.embedding).collect(),
            effective_model,
        ))
    }

    pub fn rerank(
        &self,
        query: &str,
        documents: &[String],
        top_n: usize,
        deadline: Instant,
    ) -> Result<Vec<RerankResultItem>, HttpError> {
        let endpoint = self
            .embed
            .as_ref()
            .ok_or_else(|| HttpError::InvalidUrl("embed_url is not configured".to_string()))?;
        let req = RerankRequest {
            model: self.rerank_model.clone(),
            query: query.to_string(),
            documents: documents.to_vec(),
            top_n,
        };
        let mut resp: RerankResponse = endpoint.post_json("rerank", &req, deadline)?;
        resp.results.sort_by(|a, b| {
            b.relevance_score
                .total_cmp(&a.relevance_score)
                .then_with(|| a.index.cmp(&b.index))
        });
        Ok(resp.results)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn accepts_loopback_and_rejects_non_loopback_urls() {
        assert!(LoopbackEndpoint::parse("http://127.0.0.1:18421/v1").is_ok());
        assert!(LoopbackEndpoint::parse("http://localhost:18421/v1").is_ok());
        assert!(LoopbackEndpoint::parse("http://[::1]:18421/v1").is_ok());

        for bad in [
            "https://example.com/v1",
            "http://example.com/v1",
            "http://192.168.1.5:8080/v1",
            "http://0.0.0.0:18421/v1",
            "http://localhost.evil.com:18421/v1",
            "http://user:pass@127.0.0.1:18421/v1",
            "ftp://127.0.0.1:18421/v1",
        ] {
            let err = LoopbackEndpoint::parse(bad).unwrap_err();
            assert!(
                matches!(err, HttpError::NonLoopbackUrl(_)),
                "expected NonLoopbackUrl for {bad}, got {err:?}"
            );
        }
    }

    #[test]
    fn slot_pool_enforces_max_slots_without_blocking() {
        let pool = GpuSlotPool::new(2);
        assert_eq!(pool.slots_total(), 2);
        assert_eq!(pool.slots_in_use(), 0);
        let g1 = pool.try_acquire().expect("slot 1");
        let g2 = pool.try_acquire().expect("slot 2");
        assert_eq!(pool.slots_in_use(), 2);
        assert!(pool.try_acquire().is_none(), "3rd slot must not block");
        drop(g1);
        assert_eq!(pool.slots_in_use(), 1);
        let _g3 = pool.try_acquire().expect("slot freed");
        drop(g2);
    }

    #[test]
    fn decodes_chunked_transfer_encoding() {
        let raw = b"4\r\nWiki\r\n5\r\npedia\r\n0\r\n\r\n";
        let decoded = decode_chunked(raw).expect("chunked decode");
        assert_eq!(decoded, b"Wikipedia");
    }

    #[test]
    fn chat_completions_clamps_max_output_tokens_and_uses_zero_temperature() {
        use std::net::TcpListener;
        use std::sync::{Arc, Mutex};

        let listener = TcpListener::bind("127.0.0.1:0").expect("bind loopback");
        let port = listener.local_addr().expect("addr").port();
        let captured = Arc::new(Mutex::new(String::new()));
        let captured_srv = Arc::clone(&captured);

        let srv = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().expect("accept");
            let mut raw = Vec::new();
            let mut buf = [0u8; 4096];
            loop {
                let n = stream.read(&mut buf).expect("read");
                if n == 0 {
                    break;
                }
                raw.extend_from_slice(&buf[..n]);
                if let Some(hend) = find_header_end(&raw) {
                    let headers = String::from_utf8_lossy(&raw[..hend]);
                    let content_len = headers
                        .lines()
                        .find_map(|l| {
                            let (k, v) = l.split_once(':')?;
                            if k.eq_ignore_ascii_case("content-length") {
                                v.trim().parse::<usize>().ok()
                            } else {
                                None
                            }
                        })
                        .unwrap_or(0);
                    if raw.len() >= hend + content_len {
                        let body =
                            String::from_utf8_lossy(&raw[hend..hend + content_len]).into_owned();
                        *captured_srv.lock().expect("lock") = body;
                        break;
                    }
                }
            }
            let body = r#"{"choices":[{"message":{"role":"assistant","content":"{}"}}]}"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                body.len(),
                body
            );
            stream.write_all(resp.as_bytes()).expect("write");
        });

        let client = LocalGpuClient::from_urls(Some(&format!("http://127.0.0.1:{port}/v1")), None)
            .expect("client");
        assert_eq!(client.max_output_tokens, DEFAULT_MAX_OUTPUT_TOKENS);

        let _ = client
            .chat_completions(
                vec![ChatMessage::user("hi")],
                Vec::new(),
                8192,
                Instant::now() + Duration::from_secs(5),
            )
            .expect("chat completion");
        srv.join().expect("join server");

        let body_json: Value =
            serde_json::from_str(&captured.lock().expect("lock")).expect("parse request json");
        assert_eq!(
            body_json["max_tokens"].as_u64(),
            Some(u64::from(DEFAULT_MAX_OUTPUT_TOKENS))
        );
        assert_eq!(body_json["temperature"].as_f64(), Some(0.0));
    }

    #[test]
    fn resolve_embed_model_discovers_via_models_and_falls_back_on_404() {
        use std::net::TcpListener;

        // 1. Server serving OpenAI-compatible /v1/models (llama-server / ollama).
        let listener = TcpListener::bind("127.0.0.1:0").expect("bind loopback");
        let port = listener.local_addr().expect("addr").port();
        let srv = std::thread::spawn(move || {
            for _ in 0..2 {
                let (mut stream, _) = listener.accept().expect("accept");
                let mut buf = [0u8; 4096];
                let n = stream.read(&mut buf).expect("read");
                let req = String::from_utf8_lossy(&buf[..n]);
                let body = if req.starts_with("GET /v1/models ") {
                    r#"{"object":"list","data":[{"id":"nomic-embed-text:latest"}]}"#
                } else {
                    r#"{"model":"nomic-embed-text:latest","data":[{"index":1,"embedding":[0.0,1.0]},{"index":0,"embedding":[1.0,0.0]}]}"#
                };
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                stream.write_all(resp.as_bytes()).expect("write");
            }
        });

        let client = LocalGpuClient::from_urls(None, Some(&format!("http://127.0.0.1:{port}/v1")))
            .expect("client")
            .with_embed_model("default");
        let deadline = Instant::now() + Duration::from_secs(5);
        let model = client.resolve_embed_model(deadline).expect("resolve model");
        assert_eq!(model, "nomic-embed-text:latest");

        let (vecs, used_model) = client
            .embeddings_with_model(&model, &["a".to_string(), "b".to_string()], deadline)
            .expect("embeddings");
        assert_eq!(used_model, "nomic-embed-text:latest");
        assert_eq!(vecs, vec![vec![1.0, 0.0], vec![0.0, 1.0]]);
        srv.join().expect("join server");

        // 2. Minimal server returning 404 on /v1/models falls back to "default" and /health probe succeeds.
        let listener2 = TcpListener::bind("127.0.0.1:0").expect("bind loopback 2");
        let port2 = listener2.local_addr().expect("addr 2").port();
        let srv2 = std::thread::spawn(move || {
            for _ in 0..3 {
                let (mut stream, _) = listener2.accept().expect("accept 2");
                let mut buf = [0u8; 4096];
                let n = stream.read(&mut buf).expect("read 2");
                let req = String::from_utf8_lossy(&buf[..n]);
                let resp = if req.starts_with("GET /health ") {
                    "HTTP/1.1 200 OK\r\nContent-Length: 15\r\nConnection: close\r\n\r\n{\"status\":\"ok\"}"
                } else {
                    "HTTP/1.1 404 Not Found\r\nContent-Length: 9\r\nConnection: close\r\n\r\nnot found"
                };
                stream.write_all(resp.as_bytes()).expect("write 2");
            }
        });

        let ep = LoopbackEndpoint::parse(&format!("http://127.0.0.1:{port2}/v1")).expect("ep");
        assert_eq!(
            ep.probe_reachable(Duration::from_secs(2))
                .expect("probe via /health fallback"),
            None
        );
        let client2 =
            LocalGpuClient::from_urls(None, Some(&format!("http://127.0.0.1:{port2}/v1")))
                .expect("client2")
                .with_embed_model("default");
        assert_eq!(
            client2
                .resolve_embed_model(Instant::now() + Duration::from_secs(2))
                .expect("fallback model"),
            "default"
        );
        srv2.join().expect("join server 2");
    }

    #[test]
    fn gpu_config_propagates_llm_and_embed_models_into_http_payloads() {
        use std::net::TcpListener;
        use std::sync::{Arc, Mutex};

        let listener = TcpListener::bind("127.0.0.1:0").expect("bind loopback");
        let port = listener.local_addr().expect("addr").port();
        let captured = Arc::new(Mutex::new(Vec::<(String, Value)>::new()));
        let captured_srv = Arc::clone(&captured);

        let srv = std::thread::spawn(move || {
            for _ in 0..2 {
                let (mut stream, _) = listener.accept().expect("accept");
                let mut raw = Vec::new();
                let mut buf = [0u8; 4096];
                let mut hend = None;
                let mut content_len = 0usize;
                loop {
                    let n = stream.read(&mut buf).expect("read");
                    if n == 0 {
                        break;
                    }
                    raw.extend_from_slice(&buf[..n]);
                    if hend.is_none() {
                        if let Some(pos) = find_header_end(&raw) {
                            hend = Some(pos);
                            let headers = String::from_utf8_lossy(&raw[..pos]);
                            content_len = headers
                                .lines()
                                .find_map(|l| {
                                    let (k, v) = l.split_once(':')?;
                                    if k.eq_ignore_ascii_case("content-length") {
                                        v.trim().parse::<usize>().ok()
                                    } else {
                                        None
                                    }
                                })
                                .unwrap_or(0);
                        }
                    }
                    if let Some(pos) = hend {
                        if raw.len() >= pos + content_len {
                            break;
                        }
                    }
                }
                let pos = hend.expect("headers");
                let req_line = String::from_utf8_lossy(&raw[..pos])
                    .lines()
                    .next()
                    .unwrap_or("")
                    .to_string();
                let body_val: Value =
                    serde_json::from_slice(&raw[pos..pos + content_len]).expect("json req");
                captured_srv
                    .lock()
                    .unwrap()
                    .push((req_line.clone(), body_val));

                let resp_body = if req_line.contains("/embeddings") {
                    r#"{"model":"qwen3-embedding:0.6b","data":[{"index":0,"embedding":[1.0,0.0]}]}"#
                } else {
                    r#"{"choices":[{"message":{"role":"assistant","content":"{}"}}]}"#
                };
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    resp_body.len(),
                    resp_body
                );
                stream.write_all(resp.as_bytes()).expect("write");
            }
        });

        let base_url = format!("http://127.0.0.1:{port}/v1");
        let gpu = GpuConfig {
            embed_url: Some(base_url.clone()),
            embed_model: Some("qwen3-embedding:0.6b".to_string()),
            llm_url: Some(base_url),
            llm_model: Some("qwen2.5-coder:7b-instruct-q4_K_M".to_string()),
            ..GpuConfig::default()
        };
        let client = LocalGpuClient::from_gpu_config(&gpu).expect("from_gpu_config");
        assert_eq!(client.embed_model(), "qwen3-embedding:0.6b");
        assert_eq!(client.llm_model(), "qwen2.5-coder:7b-instruct-q4_K_M");

        let deadline = Instant::now() + Duration::from_secs(5);
        let vecs = client
            .embeddings(&["hello world".to_string()], deadline)
            .expect("embeddings");
        assert_eq!(vecs, vec![vec![1.0, 0.0]]);

        let _ = client
            .chat_completions(vec![ChatMessage::user("hi")], Vec::new(), 128, deadline)
            .expect("chat completions");
        srv.join().expect("join server");

        let reqs = captured.lock().unwrap();
        assert_eq!(reqs.len(), 2);
        assert!(reqs[0].0.starts_with("POST /v1/embeddings "));
        assert_eq!(reqs[0].1["model"].as_str(), Some("qwen3-embedding:0.6b"));
        assert!(reqs[1].0.starts_with("POST /v1/chat/completions "));
        assert_eq!(
            reqs[1].1["model"].as_str(),
            Some("qwen2.5-coder:7b-instruct-q4_K_M")
        );

        // When `GpuConfig` has `embed_model: None` and `llm_model: None`, `from_gpu_config`
        // must default deterministically to `"default"` / `"local-scout"` without reading
        // process-global environment variables directly.
        let cleared = GpuConfig::default();
        let cleared_client = LocalGpuClient::from_gpu_config(&cleared).expect("cleared gpu");
        assert_eq!(cleared_client.embed_model(), "default");
        assert_eq!(cleared_client.llm_model(), "local-scout");
    }
}
