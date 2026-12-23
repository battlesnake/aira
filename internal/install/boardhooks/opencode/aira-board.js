// aira-managed: board-hook-opencode
// Checks the local AIRA message board when an OpenCode session becomes idle
// and injects a nudge prompt if unread messages are waiting.
import { execFile } from "node:child_process";

const AIRA_BIN = '@@AIRA_BINARY@@';
const HOOK_TIMEOUT_MS = 5000;
const MAX_BUFFER_BYTES = 64 * 1024;

function extractIdleSessionID(event) {
  if (!event || typeof event !== "object") return "";
  const props = event.properties || {};
  const id = props.sessionID || props.sessionId || props.id || "";
  if (!id || typeof id !== "string") return "";
  if (event.type === "session.idle") return id;
  if (event.type === "session.status") {
    const status = props.status;
    if (status === "idle" || (status && typeof status === "object" && status.type === "idle")) {
      return id;
    }
  }
  return "";
}

function runHookCheck(sessionID, cwd) {
  return new Promise((resolve) => {
    try {
      const child = execFile(
        AIRA_BIN,
        ["msg", "hook-check", "--harness", "opencode"],
        {
          timeout: HOOK_TIMEOUT_MS,
          maxBuffer: MAX_BUFFER_BYTES,
          env: { ...process.env, OPENCODE_SESSION_ID: sessionID },
        },
        (err, stdout) => {
          if (err || !stdout) {
            resolve("");
            return;
          }
          try {
            const parsed = JSON.parse(stdout.trim());
            const nudge = parsed && typeof parsed.nudge === "string" ? parsed.nudge.trim() : "";
            resolve(nudge);
          } catch {
            resolve("");
          }
        },
      );
      if (child && child.stdin) {
        child.stdin.on("error", () => {});
        child.stdin.end(JSON.stringify({ sessionID, cwd }));
      }
    } catch {
      resolve("");
    }
  });
}

async function sendNudge(client, sessionID, text) {
  if (typeof client?.session?.prompt !== "function") return;
  const parts = [{ type: "text", text }];
  try {
    const res = await client.session.prompt({ path: { id: sessionID }, body: { parts } });
    if (!res || !res.error) return;
  } catch {
    // Fall back to SDK v2 shape below.
  }
  try {
    await client.session.prompt({ sessionID, parts });
  } catch {
    // Fail open: swallow all errors.
  }
}

export const AiraBoardPlugin = async ({ client, directory, worktree } = {}) => {
  const inFlight = new Set();
  const cwd = directory || worktree || "";
  return {
    event: async ({ event } = {}) => {
      try {
        const sessionID = extractIdleSessionID(event);
        if (!sessionID || inFlight.has(sessionID)) return;
        inFlight.add(sessionID);
        try {
          const nudge = await runHookCheck(sessionID, cwd);
          if (!nudge) return;
          await sendNudge(client, sessionID, nudge);
        } finally {
          inFlight.delete(sessionID);
        }
      } catch {
        // Fail open: never disrupt the OpenCode session.
      }
    },
  };
};
