// A daemon that answered and then refuses connections restarts, as for an
// upgrade. A request that changes nothing waits for the new daemon, for a
// bounded time; a request that changes something says at once that the
// daemon restarts and that nothing of it was done.
import { afterEach, expect, test } from "bun:test";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";

import { APIError, DaemonUnreachable, Sandbox } from "../src/index.ts";
import { restart } from "../src/http.ts";

const SOME_KEY = "abx_some_key_0000000000000";

type Answer = (method: string, path: string) => [number, unknown];

/** A stand-in daemon that can stop and start again at its address. */
class RestartingDaemon {
  readonly heard: string[] = [];
  url = "";
  private server?: Server;
  private port = 0;

  constructor(private readonly answer: Answer) {}

  async start(): Promise<void> {
    const server = createServer((req: IncomingMessage, res: ServerResponse) => {
      req.resume();
      req.on("end", () => {
        this.heard.push(req.method ?? "");
        const [status, body] = this.answer(req.method ?? "", req.url ?? "");
        res.writeHead(status, { "Content-Type": "application/json" });
        res.end(JSON.stringify(body));
      });
    });
    await new Promise<void>((done) => server.listen(this.port, "127.0.0.1", done));
    this.server = server;
    this.port = (server.address() as AddressInfo).port;
    this.url = `http://127.0.0.1:${this.port}`;
  }

  async stop(): Promise<void> {
    const server = this.server;
    if (!server) return;
    this.server = undefined;
    server.closeAllConnections();
    await new Promise((done) => server.close(done));
  }
}

const daemons: RestartingDaemon[] = [];
const waitMs = restart.waitMs;

afterEach(async () => {
  restart.waitMs = waitMs;
  for (const d of daemons.splice(0)) await d.stop();
});

async function daemon(answer: Answer): Promise<RestartingDaemon> {
  const d = new RestartingDaemon(answer);
  daemons.push(d);
  await d.start();
  return d;
}

const noSandboxes: Answer = () => [200, { sandboxes: [] }];

test("a request that changes nothing waits for a restart of the daemon, and a create does not", async () => {
  const d = await daemon(noSandboxes);
  const options = { url: d.url, apiKey: SOME_KEY };
  expect(await Sandbox.list(options)).toEqual([]);
  await d.stop();

  let began = Date.now();
  const refused = await Sandbox.create(options).catch((e: unknown) => e);
  expect(refused).toBeInstanceOf(DaemonUnreachable);
  expect(String((refused as Error).message)).toContain("it restarts");
  expect(String((refused as Error).message)).toContain("nothing was done");
  expect(Date.now() - began).toBeLessThan(1000);

  setTimeout(() => void d.start(), 1000);
  began = Date.now();
  expect(await Sandbox.list(options)).toEqual([]);
  expect(Date.now() - began).toBeGreaterThanOrEqual(900);
  expect(d.heard).toEqual(["GET", "GET"]);
});

test("a daemon that never answered is not waited for", async () => {
  const d = await daemon(noSandboxes);
  const url = d.url;
  await d.stop();
  const began = Date.now();
  const e = await Sandbox.list({ url, apiKey: SOME_KEY }).catch((e: unknown) => e);
  expect(e).toBeInstanceOf(DaemonUnreachable);
  expect(String((e as Error).message)).toContain("could not be reached");
  expect(Date.now() - began).toBeLessThan(1000);
});

test("a restart is waited for a bounded time", async () => {
  const d = await daemon(noSandboxes);
  const options = { url: d.url, apiKey: SOME_KEY };
  expect(await Sandbox.list(options)).toEqual([]);
  await d.stop();
  restart.waitMs = 500;
  const began = Date.now();
  const e = await Sandbox.list(options).catch((e: unknown) => e);
  const took = Date.now() - began;
  expect(e).toBeInstanceOf(DaemonUnreachable);
  expect(String((e as Error).message)).toContain("also after");
  expect(took).toBeGreaterThanOrEqual(400);
  expect(took).toBeLessThan(5000);
});

test("a request that changes nothing goes again after daemon_stopping, and a create gets the words of the daemon", async () => {
  let stopping = 2;
  const d = await daemon((method) => {
    if (method === "GET" && stopping === 0) return [200, { sandboxes: [] }];
    if (method === "GET") stopping--;
    return [503, { error: { code: "daemon_stopping", message: "the daemon stopped before the request ended" } }];
  });
  const options = { url: d.url, apiKey: SOME_KEY };
  // The first answer: the client learns that a daemon is there.
  expect(await Sandbox.create(options).catch((e: unknown) => e)).toBeInstanceOf(APIError);
  expect(await Sandbox.list(options)).toEqual([]);
  const e = await Sandbox.create(options).catch((e: unknown) => e);
  expect(e).toBeInstanceOf(APIError);
  expect([(e as APIError).status, (e as APIError).code]).toEqual([503, "daemon_stopping"]);
  expect(d.heard).toEqual(["POST", "GET", "GET", "GET", "POST"]);
});
