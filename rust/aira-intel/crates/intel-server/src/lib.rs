//! Unix-socket NDJSON-RPC v1 daemon and CLI dispatch layer (Wave 1 `ws6` implements).

use std::path::PathBuf;

use intel_log::StubDiagnoser;
use intel_proto::{
    codes, IndexState, PingData, RpcRequest, RpcResponse, ToolName, PROTOCOL_VERSION,
};
use intel_scout::StubScout;
use intel_store::StubStore;
use intel_tools::StubTools;
use intel_verify::StubVerifier;
use thiserror::Error;

#[derive(Debug, Error)]
pub enum ServerError {
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
    #[error("serialization error: {0}")]
    Json(#[from] serde_json::Error),
}

#[derive(Debug, Clone)]
pub struct ServerConfig {
    pub socket_path: PathBuf,
}

/// Minimal placeholder dispatcher wired to the crate stubs so the workspace
/// compiles cleanly in Wave 0 and Wave 1 workers can swap in real implementations.
#[derive(Debug, Default)]
pub struct IntelServer {
    pub store: StubStore,
    pub tools: StubTools,
    pub diagnoser: StubDiagnoser,
    pub verifier: StubVerifier,
    pub scout: StubScout,
}

impl IntelServer {
    pub fn dispatch(&self, req: &RpcRequest) -> RpcResponse {
        if req.protocol_version != PROTOCOL_VERSION {
            return RpcResponse::error(
                &req.request_id,
                codes::E_INTEL_PROTOCOL,
                format!(
                    "unsupported protocol_version {} (expected {})",
                    req.protocol_version, PROTOCOL_VERSION
                ),
                IndexState::missing(),
                0,
            );
        }
        match req.tool {
            ToolName::Ping => {
                let data = serde_json::to_value(PingData {
                    pong: true,
                    protocol_version: PROTOCOL_VERSION,
                    version: env!("CARGO_PKG_VERSION").to_string(),
                })
                .expect("serialize ping");
                RpcResponse::ok(&req.request_id, IndexState::missing(), data, false, 0)
            }
            other => RpcResponse::unevaluated(
                &req.request_id,
                codes::U_INTEL_UNEVALUATED,
                format!("tool {} not yet wired in Wave 0 stub", other.as_str()),
                IndexState::missing(),
                0,
            ),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use intel_proto::ResponseStatus;

    #[test]
    fn ping_and_protocol_version_guard() {
        let server = IntelServer::default();
        let ping_req = RpcRequest::new("p1", "", "", ToolName::Ping, serde_json::json!({}));
        let ping_resp = server.dispatch(&ping_req);
        assert!(ping_resp.ok);
        assert_eq!(ping_resp.status, ResponseStatus::Ok);

        let mut bad_req = ping_req.clone();
        bad_req.protocol_version = 99;
        let bad_resp = server.dispatch(&bad_req);
        assert!(!bad_resp.ok);
        assert_eq!(bad_resp.status, ResponseStatus::Error);
        assert_eq!(bad_resp.code.as_deref(), Some(codes::E_INTEL_PROTOCOL));
    }
}
