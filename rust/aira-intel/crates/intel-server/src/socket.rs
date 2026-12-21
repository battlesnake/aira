//! Unix domain socket lifecycle (`0700` dir, `0600` socket, stale-socket safety),
//! bounded NDJSON framing (16 MiB cap), and clean `SIGTERM`/`SIGINT` shutdown.

use std::ffi::{c_int, c_short, c_ulong};
use std::fs::{self, Permissions};
use std::io::{self, BufRead, BufReader, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{FileTypeExt, MetadataExt, PermissionsExt};
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use intel_proto::{codes, IndexState, RpcRequest, RpcResponse, MAX_FRAME_BYTES};
use thiserror::Error;

use crate::{IntelServer, ServerError};

const SIGINT: c_int = 2;
const SIGTERM: c_int = 15;
const POLLIN: c_short = 0x0001;

/// Global signal flag set asynchronously by POSIX `SIGINT`/`SIGTERM` handler.
static SIGNAL_SHUTDOWN: AtomicBool = AtomicBool::new(false);

extern "C" fn handle_shutdown_signal(_sig: c_int) {
    SIGNAL_SHUTDOWN.store(true, Ordering::SeqCst);
}

#[repr(C)]
struct PollFd {
    fd: c_int,
    events: c_short,
    revents: c_short,
}

extern "C" {
    fn signal(sig: c_int, handler: extern "C" fn(c_int)) -> usize;
    fn poll(fds: *mut PollFd, nfds: c_ulong, timeout: c_int) -> c_int;
}

/// Installs async-signal-safe `SIGINT` and `SIGTERM` handlers.
pub fn install_signal_handlers() {
    SIGNAL_SHUTDOWN.store(false, Ordering::SeqCst);
    // SAFETY: `handle_shutdown_signal` only performs an atomic store on a lock-free
    // `AtomicBool`, which is async-signal-safe on POSIX platforms.
    unsafe {
        signal(SIGINT, handle_shutdown_signal);
        signal(SIGTERM, handle_shutdown_signal);
    }
}

/// Returns true if the process has received `SIGINT` or `SIGTERM`.
pub fn signal_shutdown_requested() -> bool {
    SIGNAL_SHUTDOWN.load(Ordering::SeqCst)
}

fn poll_readable(fd: c_int, timeout_ms: c_int) -> io::Result<bool> {
    let mut pfd = PollFd {
        fd,
        events: POLLIN,
        revents: 0,
    };
    // SAFETY: `pfd` is a valid single-element `pollfd` struct for the duration of the syscall.
    let rc = unsafe { poll(&mut pfd, 1, timeout_ms) };
    if rc < 0 {
        let err = io::Error::last_os_error();
        if err.kind() == io::ErrorKind::Interrupted {
            return Ok(false);
        }
        return Err(err);
    }
    Ok(rc > 0)
}

#[derive(Debug, Error)]
pub enum FrameError {
    #[error("frame exceeds maximum size of {max_bytes} bytes")]
    TooLarge { max_bytes: usize },
    #[error("frame exceeds maximum size of {max_bytes} bytes (connection closed)")]
    TooLargeClosing { max_bytes: usize },
    #[error("I/O error: {0}")]
    Io(#[from] io::Error),
}

/// Reads a single newline-delimited frame while enforcing `max_bytes` strictly
/// before unbounded buffering. Returns `Ok(None)` on clean EOF.
pub fn read_ndjson_frame<R: BufRead>(
    reader: &mut R,
    max_bytes: usize,
) -> Result<Option<Vec<u8>>, FrameError> {
    let mut buf = Vec::new();
    let mut too_large = false;
    let mut drained: usize = 0;
    let max_drain = max_bytes.saturating_add(64 * 1024);

    loop {
        let chunk = match reader.fill_buf() {
            Ok(c) => c,
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(FrameError::Io(e)),
        };
        if chunk.is_empty() {
            if too_large {
                return Err(FrameError::TooLarge { max_bytes });
            }
            if buf.is_empty() {
                return Ok(None);
            }
            if buf.last() == Some(&b'\r') {
                buf.pop();
            }
            return Ok(Some(buf));
        }

        if let Some(nl_pos) = chunk.iter().position(|&b| b == b'\n') {
            if !too_large && buf.len().saturating_add(nl_pos) <= max_bytes {
                buf.extend_from_slice(&chunk[..nl_pos]);
            } else {
                too_large = true;
            }
            reader.consume(nl_pos + 1);
            if too_large {
                return Err(FrameError::TooLarge { max_bytes });
            }
            if buf.last() == Some(&b'\r') {
                buf.pop();
            }
            return Ok(Some(buf));
        }

        let n = chunk.len();
        if !too_large {
            if buf.len().saturating_add(n) <= max_bytes {
                buf.extend_from_slice(chunk);
            } else {
                too_large = true;
                buf.clear();
                buf.shrink_to_fit();
            }
        }
        drained = drained.saturating_add(n);
        reader.consume(n);

        if too_large && drained > max_drain {
            return Err(FrameError::TooLargeClosing { max_bytes });
        }
    }
}

/// Owns a bound Unix socket path and removes it on drop ONLY if the inode still
/// matches the one created by this server instance.
#[derive(Debug)]
pub struct SocketGuard {
    path: PathBuf,
    dev: u64,
    ino: u64,
}

impl SocketGuard {
    pub fn path(&self) -> &Path {
        &self.path
    }
}

impl Drop for SocketGuard {
    fn drop(&mut self) {
        if let Ok(meta) = fs::symlink_metadata(&self.path) {
            if meta.dev() == self.dev && meta.ino() == self.ino {
                let _ = fs::remove_file(&self.path);
            }
        }
    }
}

/// Prepares parent directory (`0700`), safely removes a stale socket if and only
/// if no live daemon is listening on it, binds the Unix listener, and applies `0600`.
pub fn bind_unix_socket(socket_path: &Path) -> Result<(UnixListener, SocketGuard), ServerError> {
    if let Some(parent) = socket_path.parent().filter(|p| !p.as_os_str().is_empty()) {
        fs::create_dir_all(parent)?;
        fs::set_permissions(parent, Permissions::from_mode(0o700))?;
    }

    match fs::symlink_metadata(socket_path) {
        Ok(meta) => {
            if !meta.file_type().is_socket() {
                return Err(ServerError::SocketPathNotSocket(socket_path.to_path_buf()));
            }
            match UnixStream::connect(socket_path) {
                Ok(_live) => {
                    return Err(ServerError::AlreadyRunning(socket_path.to_path_buf()));
                }
                Err(err)
                    if matches!(
                        err.kind(),
                        io::ErrorKind::ConnectionRefused | io::ErrorKind::NotFound
                    ) =>
                {
                    // Stale socket left behind after crash or SIGKILL; safe to remove.
                    if let Err(rm_err) = fs::remove_file(socket_path) {
                        if rm_err.kind() != io::ErrorKind::NotFound {
                            return Err(ServerError::Io(rm_err));
                        }
                    }
                }
                Err(err) => return Err(ServerError::Io(err)),
            }
        }
        Err(err) if err.kind() == io::ErrorKind::NotFound => {}
        Err(err) => return Err(ServerError::Io(err)),
    }

    let listener = UnixListener::bind(socket_path)?;
    fs::set_permissions(socket_path, Permissions::from_mode(0o600))?;
    let meta = fs::symlink_metadata(socket_path)?;
    let guard = SocketGuard {
        path: socket_path.to_path_buf(),
        dev: meta.dev(),
        ino: meta.ino(),
    };
    Ok((listener, guard))
}

/// Handle returned by [`IntelServer::spawn`] to control a running background daemon.
pub struct ServerHandle {
    socket_path: PathBuf,
    shutdown_flag: Arc<AtomicBool>,
    join_handle: Option<JoinHandle<Result<(), ServerError>>>,
}

impl ServerHandle {
    pub fn socket_path(&self) -> &Path {
        &self.socket_path
    }

    pub fn request_shutdown(&self) {
        self.shutdown_flag.store(true, Ordering::SeqCst);
        // Poke the listener to wake `poll()` immediately.
        let _ = UnixStream::connect(&self.socket_path);
    }

    pub fn shutdown(mut self) -> Result<(), ServerError> {
        self.request_shutdown();
        if let Some(handle) = self.join_handle.take() {
            match handle.join() {
                Ok(res) => res,
                Err(_) => Err(ServerError::ThreadJoin("accept loop panicked".to_string())),
            }
        } else {
            Ok(())
        }
    }
}

impl Drop for ServerHandle {
    fn drop(&mut self) {
        self.request_shutdown();
        if let Some(handle) = self.join_handle.take() {
            let _ = handle.join();
        }
    }
}

struct ConnCountGuard {
    counter: Arc<AtomicUsize>,
}

impl Drop for ConnCountGuard {
    fn drop(&mut self) {
        self.counter.fetch_sub(1, Ordering::SeqCst);
    }
}

pub(crate) fn run_accept_loop(
    server: Arc<IntelServer>,
    listener: UnixListener,
    _guard: SocketGuard,
    local_shutdown: Arc<AtomicBool>,
    watch_os_signals: bool,
) -> Result<(), ServerError> {
    listener.set_nonblocking(true)?;
    let active_conns = Arc::new(AtomicUsize::new(0));
    let conn_threads: Arc<Mutex<Vec<JoinHandle<()>>>> = Arc::new(Mutex::new(Vec::new()));
    let max_connections = server.config().max_connections;
    let raw_fd = listener.as_raw_fd();

    loop {
        if local_shutdown.load(Ordering::SeqCst)
            || (watch_os_signals && signal_shutdown_requested())
        {
            break;
        }

        match poll_readable(raw_fd, 50) {
            Ok(false) => continue,
            Ok(true) => {}
            Err(e) => return Err(ServerError::Io(e)),
        }

        if local_shutdown.load(Ordering::SeqCst)
            || (watch_os_signals && signal_shutdown_requested())
        {
            break;
        }

        loop {
            match listener.accept() {
                Ok((stream, _addr)) => {
                    let prev = active_conns.fetch_add(1, Ordering::SeqCst);
                    if prev >= max_connections {
                        active_conns.fetch_sub(1, Ordering::SeqCst);
                        let resp = RpcResponse::unevaluated(
                            "",
                            codes::U_INTEL_UNEVALUATED,
                            format!("server connection limit ({max_connections}) reached"),
                            IndexState::missing(),
                            0,
                        );
                        let mut writer = stream;
                        let _ = write_ndjson_response(&mut writer, &resp);
                        continue;
                    }

                    let srv = Arc::clone(&server);
                    let active_clone = Arc::clone(&active_conns);
                    let handle =
                        thread::Builder::new()
                            .name("intel-conn".to_string())
                            .spawn(move || {
                                let _guard = ConnCountGuard {
                                    counter: active_clone,
                                };
                                handle_connection(srv, stream);
                            });

                    if let Ok(h) = handle {
                        if let Ok(mut list) = conn_threads.lock() {
                            list.retain(|existing| !existing.is_finished());
                            list.push(h);
                        }
                    }
                }
                Err(err) if err.kind() == io::ErrorKind::WouldBlock => break,
                Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
                Err(err) => return Err(ServerError::Io(err)),
            }
        }
    }

    drop(listener);

    if let Ok(mut list) = conn_threads.lock() {
        for h in list.drain(..) {
            let _ = h.join();
        }
    }

    server.shutdown_pools();
    Ok(())
}

fn handle_connection(server: Arc<IntelServer>, stream: UnixStream) {
    let _ = stream.set_nonblocking(false);
    let _ = stream.set_read_timeout(Some(Duration::from_secs(30)));
    let _ = stream.set_write_timeout(Some(Duration::from_secs(30)));

    let Ok(mut writer) = stream.try_clone() else {
        return;
    };
    let mut reader = BufReader::new(stream);
    let max_frame = server.config().max_frame_bytes.min(MAX_FRAME_BYTES);

    loop {
        let start = Instant::now();
        match read_ndjson_frame(&mut reader, max_frame) {
            Ok(None) => break,
            Ok(Some(bytes)) => {
                let resp = process_raw_frame(&server, &bytes, start);
                if write_ndjson_response(&mut writer, &resp).is_err() {
                    break;
                }
            }
            Err(FrameError::TooLarge { max_bytes }) => {
                let resp = RpcResponse::error(
                    "",
                    codes::E_INTEL_PROTOCOL,
                    format!("request frame exceeds maximum size of {max_bytes} bytes"),
                    IndexState::missing(),
                    start.elapsed().as_millis() as u64,
                );
                if write_ndjson_response(&mut writer, &resp).is_err() {
                    break;
                }
            }
            Err(FrameError::TooLargeClosing { max_bytes }) => {
                let resp = RpcResponse::error(
                    "",
                    codes::E_INTEL_PROTOCOL,
                    format!("request frame exceeds maximum size of {max_bytes} bytes"),
                    IndexState::missing(),
                    start.elapsed().as_millis() as u64,
                );
                let _ = write_ndjson_response(&mut writer, &resp);
                break;
            }
            Err(FrameError::Io(_)) => break,
        }
    }
}

fn process_raw_frame(server: &IntelServer, bytes: &[u8], start: Instant) -> RpcResponse {
    if bytes.iter().all(|b| b.is_ascii_whitespace()) {
        return RpcResponse::error(
            "",
            codes::E_INTEL_PROTOCOL,
            "empty JSON frame",
            IndexState::missing(),
            start.elapsed().as_millis() as u64,
        );
    }

    let text = match std::str::from_utf8(bytes) {
        Ok(s) => s,
        Err(e) => {
            return RpcResponse::error(
                "",
                codes::E_INTEL_PROTOCOL,
                format!("invalid UTF-8 frame: {e}"),
                IndexState::missing(),
                start.elapsed().as_millis() as u64,
            );
        }
    };

    match serde_json::from_str::<RpcRequest>(text) {
        Ok(req) => server.dispatch_routed(&req),
        Err(err) => {
            let req_id = extract_request_id(text).unwrap_or_default();
            RpcResponse::error(
                req_id,
                codes::E_INTEL_PROTOCOL,
                format!("malformed RPC request: {err}"),
                IndexState::missing(),
                start.elapsed().as_millis() as u64,
            )
        }
    }
}

fn extract_request_id(text: &str) -> Option<String> {
    let val: serde_json::Value = serde_json::from_str(text).ok()?;
    val.get("request_id")
        .and_then(|v| v.as_str())
        .map(ToOwned::to_owned)
}

fn write_ndjson_response<W: Write>(writer: &mut W, resp: &RpcResponse) -> io::Result<()> {
    let mut line =
        serde_json::to_string(resp).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;
    line.push('\n');
    writer.write_all(line.as_bytes())?;
    writer.flush()
}

pub fn spawn_server(server: Arc<IntelServer>) -> Result<ServerHandle, ServerError> {
    let socket_path = server.config().socket_path.clone();
    let (listener, guard) = bind_unix_socket(&socket_path)?;
    let shutdown_flag = Arc::new(AtomicBool::new(false));
    let flag_clone = Arc::clone(&shutdown_flag);

    let join_handle = thread::Builder::new()
        .name("intel-accept".to_string())
        .spawn(move || run_accept_loop(server, listener, guard, flag_clone, false))?;

    Ok(ServerHandle {
        socket_path,
        shutdown_flag,
        join_handle: Some(join_handle),
    })
}
