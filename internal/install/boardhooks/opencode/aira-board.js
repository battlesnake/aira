// aira-managed: board-hook-opencode
// Checks the local AIRA message board when an OpenCode turn ends, and gives the
// session a notice if unread messages are waiting. OpenCode 2 plugin API.
import { execFile } from "node:child_process";

const AIRA_BIN = '@@AIRA_BINARY@@';
const HOOK_TIMEOUT_MS = 5000;

// hookCheck returns the notice, or "" when there is none or the check failed.
function hookCheck(sessionID, cwd) {
  return new Promise((resolve) => {
    const child = execFile(
      AIRA_BIN,
      ["msg", "hook-check", "--harness", "opencode"],
      { timeout: HOOK_TIMEOUT_MS, env: { ...process.env, OPENCODE_SESSION_ID: sessionID } },
      (err, stdout) => {
        try {
          resolve(err || !stdout ? "" : JSON.parse(stdout).nudge || "");
        } catch {
          resolve("");
        }
      },
    );
    child.stdin.on("error", () => {});
    child.stdin.end(JSON.stringify({ sessionID, cwd }));
  });
}

export default {
  id: "aira-board",
  setup(ctx) {
    async function turnEnded(sessionID) {
      const session = await ctx.session.get({ sessionID });
      // One server runs an instance of this plugin per directory, and each gets the
      // events of every session. A subagent session reports to its parent instead.
      const cwd = session.location.directory;
      if (session.parentID || cwd !== ctx.location.directory) return;
      const text = await hookCheck(sessionID, cwd);
      if (text) await ctx.session.synthetic({ sessionID, text, description: "AIRA board" });
    }

    const controller = new AbortController();
    (async () => {
      const events = ctx.event.subscribe({
        signal: controller.signal,
        types: ["session.execution.succeeded"],
      });
      for await (const event of events) {
        // Not awaited: one slow check must not hold up another session's.
        turnEnded(event.data.sessionID).catch(() => {});
      }
    })().catch(() => {});
    return () => controller.abort();
  },
};
