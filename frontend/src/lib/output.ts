import { ApiError, type Client } from "./api";
import type { Deployment } from "./types";

// gather collects items and hands over the whole list, but not for every single
// one: drawing thousands of lines takes longer than receiving them.
export function gather<T>(onChange: (list: T[]) => void, pause = 250) {
  const list: T[] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;
  return {
    add(item: T) {
      list.push(item);
      timer ??= setTimeout(() => {
        timer = undefined;
        onChange([...list]);
      }, pause);
    },
    stop() {
      clearTimeout(timer);
    },
  };
}

// keepFollowing loads the last lines and then follows the new ones. When the
// connection ends, for example because the server was restarted, it begins again.
// A request that the server refuses is not repeated.
export async function keepFollowing<T>(
  client: Client,
  paths: { last: string; live: string },
  on: { lines: (lines: T[]) => void; line: (line: T) => void; error: (message: string) => void },
  signal: AbortSignal,
  pause = 3000
): Promise<void> {
  while (!signal.aborted) {
    try {
      on.lines(await client.get<T[]>(paths.last, signal));
      await client.stream(paths.live, (_, line) => on.line(line as T), signal);
    } catch (reason) {
      if (signal.aborted) return;
      on.error((reason as Error).message);
      if (reason instanceof ApiError && reason.status >= 400 && reason.status < 500) return;
    }
    await new Promise<void>((resolve) => {
      const timer = setTimeout(resolve, pause);
      signal.addEventListener("abort", () => (clearTimeout(timer), resolve()), { once: true });
    });
  }
}

// notRunning returns the newest deployment of every environment in which nothing
// runs although it should: the first deployment has failed or is going on.
export function notRunning(newestFirst: Deployment[], now = new Date()): Deployment[] {
  const seen = new Set(newestFirst.filter((d) => d.status === "active").map((d) => d.environment));
  return newestFirst.filter((d) => {
    if (seen.has(d.environment)) return false;
    seen.add(d.environment);
    const over = d.expires_at !== undefined && new Date(d.expires_at) < now;
    return d.status === "deploying" || (d.status === "failed" && !over);
  });
}

// withVariables returns the environments to choose from when variables are shown.
// Every pull request had one of its own: those that are over are left out.
export function withVariables(newestFirst: Deployment[]): string[] {
  const running = newestFirst.filter((d) => d.status === "active");
  const lasting = newestFirst.filter((d) => d.expires_at === undefined);
  return [...new Set([...running, ...lasting].map((d) => d.environment))];
}
