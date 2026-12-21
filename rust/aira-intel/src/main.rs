//! `aira-intel` binary entry point (Wave 1 `ws6` implements full CLI & daemon).

use intel_proto::{resolve_socket_path, RpcRequest, ToolName};
use intel_server::IntelServer;

fn main() {
    let mut args = std::env::args().skip(1);
    match args.next().as_deref() {
        Some("--version") | Some("-V") => {
            println!("aira-intel {}", env!("CARGO_PKG_VERSION"));
        }
        Some("ping") => {
            let server = IntelServer::default();
            let req = RpcRequest::new("cli-ping", "", "", ToolName::Ping, serde_json::json!({}));
            let resp = server.dispatch(&req);
            println!(
                "{}",
                serde_json::to_string(&resp).expect("serialize ping response")
            );
        }
        _ => {
            let sock = resolve_socket_path()
                .map(|p| p.display().to_string())
                .unwrap_or_else(|| "<unresolved>".to_string());
            eprintln!(
                "aira-intel {} (Wave 0 contract stub; default socket: {sock})",
                env!("CARGO_PKG_VERSION")
            );
        }
    }
}
