import http from "node:http";
import { spawn } from "node:child_process";
import type { AddressInfo } from "node:net";

/** A node server running `git http-backend` for upload-pack and answering receive-pack (or everything) with 401. */
export async function backendServer(root: string, opts: { denyAll?: boolean; redirectTo?: string; host?: string; port?: number; denyReceive?: boolean } = {}) {
  const arrivals: string[] = [];
  // Mutable so a test can start denying after the clone has been served.
  const control = { denyAll: opts.denyAll ?? false, denyReceive: opts.denyReceive ?? true };
  const server = http.createServer((req, res) => {
    const url = new URL(req.url ?? "/", "http://x");
    arrivals.push(`${req.method} ${url.pathname}${url.search}`);
    if (opts.redirectTo !== undefined) {
      res.writeHead(302, { location: `${opts.redirectTo}${url.pathname}${url.search}` });
      res.end();
      return;
    }
    const receive = url.pathname.endsWith("/git-receive-pack") || url.searchParams.get("service") === "git-receive-pack";
    if (control.denyAll || (receive && control.denyReceive)) {
      res.writeHead(401, { "WWW-Authenticate": 'Basic realm="forge"', "content-type": "text/plain" });
      res.end("denied");
      return;
    }
    const cgi = spawn("git", ["http-backend"], {
      env: {
        PATH: process.env.PATH ?? "", GIT_PROJECT_ROOT: root, GIT_HTTP_EXPORT_ALL: "1",
        GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null",
        REQUEST_METHOD: req.method ?? "GET", PATH_INFO: url.pathname, QUERY_STRING: url.search.replace(/^\?/, ""),
        CONTENT_TYPE: req.headers["content-type"] ?? "", REMOTE_USER: "tester", REMOTE_ADDR: "127.0.0.1",
        ...(req.headers["content-length"] ? { CONTENT_LENGTH: req.headers["content-length"] } : {}),
        ...(req.headers["content-encoding"] ? { HTTP_CONTENT_ENCODING: req.headers["content-encoding"] } : {}),
      },
    });
    req.pipe(cgi.stdin);
    const chunks: Buffer[] = [];
    cgi.stdout.on("data", (c: Buffer) => chunks.push(c));
    cgi.on("close", () => {
      const out = Buffer.concat(chunks);
      const split = out.indexOf("\r\n\r\n");
      const head = out.subarray(0, split).toString().split("\r\n");
      const headers: Record<string, string> = {};
      let status = 200;
      for (const line of head) {
        const i = line.indexOf(":");
        if (i < 0) continue;
        const k = line.slice(0, i).trim();
        const v = line.slice(i + 1).trim();
        if (k.toLowerCase() === "status") status = Number.parseInt(v, 10); else headers[k] = v;
      }
      res.writeHead(status, headers);
      res.end(out.subarray(split + 4));
    });
  });
  await new Promise<void>((resolve) => server.listen(opts.port ?? 0, opts.host ?? "127.0.0.1", resolve));
  const port = (server.address() as AddressInfo).port;
  return { port, arrivals, control, origin: `http://127.0.0.1:${port}`, url: `http://127.0.0.1:${port}/remote.git`,
    close: () => new Promise<void>((resolve) => { server.close(() => resolve()); server.closeAllConnections(); }) };
}

