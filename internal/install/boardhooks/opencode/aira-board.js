// aira-managed: board-hook-opencode
// Tells an OpenCode session about unread items on the local AIRA message board:
// with its next prompt, and for a direct message also when a turn ends or while
// it is idle.
// OpenCode 2 plugin API.
import { execFile } from "node:child_process";

const AIRA_BIN = '@@AIRA_BINARY@@';
const HOOK_TIMEOUT_MS = 5000;
const TICK_MS = 30000;

// hookCheck runs one aira hook check with input on stdin and returns its answer,
// {} when there is none or the check failed.
function hookCheck(args, input, env) {
  return new Promise((resolve) => {
    const child = execFile(
      AIRA_BIN,
      ["msg", "hook-check", "--harness", "opencode", ...args],
      { timeout: HOOK_TIMEOUT_MS, env: { ...process.env, ...env } },
      (err, stdout) => {
        try {
          resolve((!err && stdout && JSON.parse(stdout)) || {});
        } catch {
          resolve({});
        }
      },
    );
    child.stdin.on("error", () => {});
    child.stdin.end(JSON.stringify(input));
  });
}

export default {
  id: "aira-board",
  setup(ctx) {
    // The sessions of this directory that ran a turn since setup. One server runs
    // an instance of this plugin per directory, and each gets the events of every
    // session. A subagent session reports to its parent instead.
    const own = new Set();
    let outcomes = []; // of the notices given since the last answered tick

    const give = (sessionID, text, options) =>
      ctx.session.synthetic({ sessionID, text, description: "AIRA board", ...options });

    async function ownDirectory(sessionID) {
      const session = await ctx.session.get({ sessionID });
      const cwd = session.location.directory;
      return !session.parentID && cwd === ctx.location.directory ? cwd : undefined;
    }

    async function check(sessionID, cwd, turnStart) {
      const { nudge } = await hookCheck([], { sessionID, cwd, turnStart }, { OPENCODE_SESSION_ID: sessionID });
      return nudge;
    }

    async function onTurn(sessionID, ended) {
      const cwd = await ownDirectory(sessionID);
      if (!cwd) return;
      own.add(sessionID);
      const nudge = ended && (await check(sessionID, cwd, false));
      if (nudge) await give(sessionID, nudge);
    }

    // The notice goes in before the prompt and must not start a turn by itself.
    async function onPrompt(sessionID) {
      const cwd = await ownDirectory(sessionID);
      const nudge = cwd && (await check(sessionID, cwd, true));
      if (nudge) await give(sessionID, nudge, { resume: false });
    }

    async function tick() {
      if (own.size === 0) return;
      const reported = outcomes;
      outcomes = [];
      const { notices } = await hookCheck(["--due"], { sessions: [...own], outcomes: reported });
      if (!notices) {
        outcomes = [...reported, ...outcomes];
        return;
      }
      for (const { session_id, text } of notices) {
        try {
          await give(session_id, text);
          outcomes.push({ session_id });
        } catch (err) {
          outcomes.push({ session_id, error: String(err).slice(0, 200) });
        }
      }
    }

    // A failed check must not refuse the prompt.
    const prompts = Promise.resolve(ctx.session.hook("prompt", ({ sessionID }) => onPrompt(sessionID).catch(() => {})));
    prompts.catch(() => {});
    const timer = setInterval(() => tick().catch(() => {}), TICK_MS);
    timer.unref?.(); // never keep a finished `opencode run` alive
    const controller = new AbortController();
    (async () => {
      const events = ctx.event.subscribe({
        signal: controller.signal,
        types: ["session.execution.started", "session.execution.succeeded"],
      });
      for await (const event of events) {
        // Not awaited: one slow check must not hold up another session's.
        onTurn(event.data.sessionID, event.type === "session.execution.succeeded").catch(() => {});
      }
    })().catch(() => {});
    return () => {
      clearInterval(timer);
      controller.abort();
      prompts.then((hook) => hook.dispose()).catch(() => {});
    };
  },
};
