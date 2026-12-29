//! Unix-socket NDJSON-RPC v1 client shared by the `aira-intel` CLI and tests.

use std::io::{self, BufReader, Write};
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::time::{Duration, Instant};

use intel_proto::{codes, RpcRequest, RpcResponse, MAX_FRAME_BYTES};
use thiserror::Error;

use crate::socket::{read_ndjson_frame, FrameError};

#[derive(Debug, Error)]
pub enum ClientError {
    #[error("daemon unavailable: {0}")]
    Unavailable(io::Error),
    #[error("RPC timed out: {0}")]
    Timeout(io::Error),
    #[error("frame error: {0}")]
    Frame(#[from] FrameError),
    #[error("I/O error: {0}")]
    Io(#[from] io::Error),
    #[error("serialization error: {0}")]
    Json(#[from] serde_json::Error),
    #[error("daemon closed connection without sending a response")]
    EmptyResponse,
}

/// Thin NDJSON-RPC v1 Unix socket client.
pub struct UnixRpcClient;

impl UnixRpcClient {
    /// Sends a single [`RpcRequest`], with `timeout` as its limit, and reads one [`RpcResponse`].
    pub fn call(
        socket_path: &Path,
        req: &RpcRequest,
        timeout: Duration,
    ) -> Result<RpcResponse, ClientError> {
        let mut req = req.clone();
        req.timeout_ms.get_or_insert(timeout.as_millis() as u64);
        let mut line = serde_json::to_string(&req)?;
        line.push('\n');
        let raw = Self::send_raw_line(socket_path, line.as_bytes(), timeout)?;
        let resp: RpcResponse = serde_json::from_slice(&raw)?;
        Ok(resp)
    }

    /// Sends a request and converts transport unavailability/timeouts into
    /// protocol v1 `unevaluated` envelopes (`U_INTEL_UNAVAILABLE` / `U_INTEL_TIMEOUT`).
    pub fn call_or_response(
        socket_path: &Path,
        req: &RpcRequest,
        timeout: Duration,
    ) -> RpcResponse {
        let start = Instant::now();
        match Self::call(socket_path, req, timeout) {
            Ok(resp) => resp,
            Err(ClientError::Unavailable(e)) => RpcResponse::unevaluated(
                &req.request_id,
                codes::U_INTEL_UNAVAILABLE,
                format!(
                    "aira-intel daemon unreachable at {}: {e}",
                    socket_path.display()
                ),
                None,
                start.elapsed().as_millis() as u64,
            ),
            Err(ClientError::Timeout(e)) => RpcResponse::unevaluated(
                &req.request_id,
                codes::U_INTEL_TIMEOUT,
                format!(
                    "aira-intel RPC timed out after {} ms: {e}",
                    start.elapsed().as_millis()
                ),
                None,
                start.elapsed().as_millis() as u64,
            ),
            Err(other) => RpcResponse::error(
                &req.request_id,
                codes::E_INTEL_INTERNAL,
                other.to_string(),
                None,
                start.elapsed().as_millis() as u64,
            ),
        }
    }

    /// Sends raw bytes over a new Unix socket connection and reads one NDJSON reply frame.
    pub fn send_raw_line(
        socket_path: &Path,
        payload: &[u8],
        timeout: Duration,
    ) -> Result<Vec<u8>, ClientError> {
        let mut stream = UnixStream::connect(socket_path).map_err(|e| match e.kind() {
            io::ErrorKind::NotFound | io::ErrorKind::ConnectionRefused => {
                ClientError::Unavailable(e)
            }
            io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock => ClientError::Timeout(e),
            _ => ClientError::Io(e),
        })?;

        stream.set_read_timeout(Some(timeout))?;
        stream.set_write_timeout(Some(timeout))?;

        stream.write_all(payload).map_err(map_io_err)?;
        stream.flush().map_err(map_io_err)?;

        let mut reader = BufReader::new(stream);
        match read_ndjson_frame(&mut reader, MAX_FRAME_BYTES) {
            Ok(Some(bytes)) => Ok(bytes),
            Ok(None) => Err(ClientError::EmptyResponse),
            Err(FrameError::Io(e)) => Err(map_io_err(e)),
            Err(other) => Err(ClientError::Frame(other)),
        }
    }
}

fn map_io_err(e: io::Error) -> ClientError {
    match e.kind() {
        io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock => ClientError::Timeout(e),
        io::ErrorKind::ConnectionRefused | io::ErrorKind::NotFound => ClientError::Unavailable(e),
        _ => ClientError::Io(e),
    }
}
