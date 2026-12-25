import { afterEach, expect, test, vi } from "vitest";
import { ApiError, Client } from "./api";

afterEach(() => vi.unstubAllGlobals());

function answer(body: BodyInit | null, init?: ResponseInit) {
  const fetch = vi.fn<typeof globalThis.fetch>(async () => new Response(body, init));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

test("sends the token and decodes the answer", async () => {
  const fetch = answer('{"name":"shop"}');
  expect(await new Client("http://api", "secret").get("/projects/shop")).toEqual({ name: "shop" });
  const [url, init] = fetch.mock.calls[0];
  expect(url).toBe("http://api/api/v1/projects/shop");
  expect(init?.headers).toEqual({ Authorization: "Bearer secret" });
});

test("an answer without content is fine", async () => {
  answer(null, { status: 204 });
  expect(await new Client("", "t").request("DELETE", "/x")).toBeUndefined();
});

test("shows the message of the server and signs out on 401 only", async () => {
  const signedOut = vi.fn();
  const client = new Client("", "t", signedOut);
  answer('{"error":"conflict: running"}', { status: 409 });
  await expect(client.post("/x")).rejects.toEqual(new ApiError("Conflict: running", 409));
  expect(signedOut).not.toHaveBeenCalled();
  answer("<html>", { status: 401 });
  await expect(client.get("/x")).rejects.toThrow("status 401");
  expect(signedOut).toHaveBeenCalledOnce();
});

test("a server that is not there", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => Promise.reject(new TypeError("Failed to fetch"))));
  await expect(new Client("http://api", null).get("/x")).rejects.toThrow("http://api does not answer");
});

test("reads events that arrive in pieces", async () => {
  const pieces = ['data: {"line":"a', '"}\n', "\n: still here\n\nevent: end\nda", 'ta: {"status":"success"}\n\n'];
  answer(
    new ReadableStream({
      start(controller) {
        pieces.forEach((p) => controller.enqueue(new TextEncoder().encode(p)));
        controller.close();
      },
    })
  );
  const seen: unknown[] = [];
  await new Client("", "t").stream("/x", (event, data) => seen.push([event, data]), new AbortController().signal);
  expect(seen).toEqual([
    ["", { line: "a" }],
    ["end", { status: "success" }],
  ]);
});
