import { expect, test } from "vitest";
import { between, formatBytes, formatDate, formatDuration, stripAnsi, webAddress } from "./utils";

test("dates", () => {
  const now = new Date("2026-06-15T12:00:00Z");
  expect(formatDate("2026-06-15T11:59:40Z", now)).toBe("just now");
  expect(formatDate("2026-06-15T09:00:00Z", now)).toBe("3h ago");
  expect(formatDate("2026-06-13T09:00:00Z", now)).toBe("2d ago");
  expect(formatDate("0001-01-01T00:00:00Z", now)).toBe("never");
  expect(formatDate(null, now)).toBe("never");
  expect(between("2026-06-15T11:58:00Z", null, now)).toBe("2m 0s");
  expect(between(null, null, now)).toBe("");
});

test("durations and sizes", () => {
  expect([0.42, 59.9, 60, 3700].map(formatDuration)).toEqual(["0.4s", "1m 0s", "1m 0s", "1h 1m"]);
  expect([0, 1023, 1024, 5 * 1024 ** 3].map(formatBytes)).toEqual(["0 B", "1023 B", "1.0 KiB", "5.0 GiB"]);
});

test("color codes are removed", () => {
  expect(stripAnsi("\u001b[32mok\u001b[0m done")).toBe("ok done");
});

test("only web addresses become links", () => {
  expect(webAddress("https://github.com/a/b.git")).toBe("https://github.com/a/b");
  expect(webAddress("git@github.com:a/b.git")).toBeNull();
  expect(webAddress("javascript:alert(1)")).toBeNull();
});
