import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ApiError, Client } from "./api";
import { gather, keepFollowing, notRunning, withVariables } from "./output";
import type { Deployment } from "./types";

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

test("a long output is drawn a few times, not once per line", async () => {
  const drawn: number[][] = [];
  const lines = gather<number>((list) => drawn.push(list), 100);
  for (let i = 0; i < 50000; i++) lines.add(i);
  await vi.advanceTimersByTimeAsync(100);
  expect(drawn).toHaveLength(1);
  expect(drawn[0]).toHaveLength(50000);
  lines.add(50000);
  await vi.advanceTimersByTimeAsync(100);
  expect(drawn[1].at(-1)).toBe(50000);
  expect(drawn[0]).toHaveLength(50000);
  lines.add(50001);
  lines.stop();
  await vi.advanceTimersByTimeAsync(1000);
  expect(drawn).toHaveLength(2);
});

function followed(client: Partial<Client>) {
  const abort = new AbortController();
  const seen: unknown[] = [];
  const end = keepFollowing<string>(
    client as Client,
    { last: "/logs", live: "/logs/stream" },
    { lines: (l) => seen.push(l), line: (l) => seen.push(l), error: (m) => seen.push(`error: ${m}`) },
    abort.signal,
    1000
  );
  return { abort, seen, end };
}

test("the output goes on after the server was restarted", async () => {
  let round = 0;
  const get = vi.fn(async () => {
    round++;
    if (round === 2) throw new ApiError("does not answer", 0);
    return [`last ${round}`];
  });
  const stream = vi.fn(async (_path: string, onEvent: (event: string, data: unknown) => void) => {
    onEvent("", `new ${round}`);
  });
  const { abort, seen, end } = followed({ get, stream } as Partial<Client>);
  await vi.advanceTimersByTimeAsync(2500);
  expect(seen).toEqual([["last 1"], "new 1", "error: does not answer", ["last 3"], "new 3"]);
  abort.abort();
  await end;
  expect(vi.getTimerCount()).toBe(0);
});

test("a refused request is not repeated", async () => {
  const get = vi.fn(async () => Promise.reject(new ApiError("Not allowed", 403)));
  const { seen, end } = followed({ get } as Partial<Client>);
  await end;
  expect(seen).toEqual(["error: Not allowed"]);
});

test("environments in which nothing runs", () => {
  const d = (environment: string, status: string, version: number, expires_at?: string) =>
    ({ environment, status, version, expires_at }) as Deployment;
  const now = new Date("2026-06-15T12:00:00Z");
  const list = [
    d("staging", "failed", 3),
    d("qa", "failed", 2),
    d("qa", "failed", 1),
    d("staging", "active", 2),
    d("pr-7", "stopped", 1),
    d("pr-8", "failed", 1, "2026-06-15T11:00:00Z"),
    d("eu", "deploying", 1),
  ];
  expect(notRunning(list, now).map((x) => `${x.environment} v${x.version}`)).toEqual(["qa v2", "eu v1"]);
});

test("previews that are over do not fill the list of environments", () => {
  const d = (environment: string, status: string, expires_at?: string) => ({ environment, status, expires_at }) as Deployment;
  const over = Array.from({ length: 50 }, (_, n) => d(`pr-${n}`, "stopped", "2026-06-15T12:00:00Z"));
  const list = [...over, d("pr-77", "active", "2026-06-15T12:00:00Z"), d("qa", "failed"), d("staging", "stopped"), d("qa", "failed")];
  expect(withVariables(list)).toEqual(["pr-77", "qa", "staging"]);
});
