// A fake driver for test/claude-checker-init-supervisor.test.ts. The supervisor launches it exactly as it launches the real
// driver (same argv, fd 3 pipe), and the behaviour comes from the "cli" argument: /case/<behavior>/<unique marker>.
import { spawn } from "node:child_process";
import fs from "node:fs";
import { parseProbeArgs, serializeRecord } from "../../claude-checker-init.probe.js";
import type { ProbeRecord } from "../../claude-checker-init.probe.js";
import { countsFor, fullSequence } from "./sequence.js";

const args = parseProbeArgs(process.argv.slice(3));
if (process.argv[2] !== "--supervised-driver" || !args) process.exit(2);
const behavior = args.cli.split("/")[2];
const records = fullSequence(args.mode, { cliVersion: args.cliVersion, sdkVersion: args.sdkVersion });
const lines = records.map(serializeRecord);

function write(fd: number, text: string): void {
  const bytes = Buffer.from(text);
  let offset = 0;
  while (offset < bytes.length) offset += fs.writeSync(fd, bytes, offset);
}
const emit = (list: readonly string[]): void => { for (const line of list) write(3, `${line}\n`); };
const failRecord = (reason: "init_missing"): string => serializeRecord({ probe: "fail", reason });
// A driver that never finishes must still not outlive a broken supervisor by long.
const lingerForever = (): void => {
  setInterval(() => {}, 1000);
  setTimeout(() => process.exit(3), 30_000);
};
const withMode = (record: ProbeRecord): ProbeRecord =>
  record.probe === "leg" || record.probe === "arm" ? { ...record, mode: record.mode === "argv" ? "initialize" : "argv" } as ProbeRecord : record;

switch (behavior) {
  case "clean":
    emit(lines);
    break;
  case "startup-throw":
    throw new Error(`startup failure for ${args.cli}`);
  case "noise":
    write(1, `stdout marker ${args.cli}\n`);
    write(2, `stderr marker ${args.cli}\n`);
    emit(lines.slice(0, 2));
    write(2, `{"probe":"fail","reason":"timeout"} ${args.cli}\n`);
    write(1, `{"probe":"ok"} ${args.cli}\n`);
    emit(lines.slice(2));
    break;
  case "missing-record":
    emit(lines.filter((_, i) => i !== 2));
    break;
  case "wrong-mode":
    emit([lines[0]!, serializeRecord(withMode(records[1]!)), ...lines.slice(2)]);
    break;
  case "out-of-order":
    emit([lines[1]!, lines[0]!, ...lines.slice(2)]);
    break;
  case "duplicate-identity":
    emit([lines[0]!, lines[0]!, ...lines.slice(1)]);
    break;
  case "terminal-only":
    emit(lines.slice(-1));
    break;
  case "incomplete":
    emit(lines.slice(0, -1));
    break;
  case "exit1-after-terminal":
    emit(lines);
    process.exitCode = 1;
    break;
  case "dup-member":
    emit([lines[0]!, lines[1]!.replace('{"probe":', '{"probe":"fail","probe":'), ...lines.slice(2)]);
    break;
  case "proto-key":
    emit([lines[0]!, `{"__proto__":{},${lines[1]!.slice(1)}`, ...lines.slice(2)]);
    break;
  case "oversized-line":
    emit([lines[0]!, "x".repeat(5000), ...lines.slice(2)]);
    break;
  case "oversized-partial":
    emit([lines[0]!]);
    write(3, "x".repeat(5000));
    lingerForever();
    break;
  case "extra-after-terminal":
    emit([...lines, lines[0]!]);
    break;
  case "extra-count-after-terminal":
    emit([...lines, ...lines]);
    break;
  case "fail-record":
    emit([...lines.slice(0, 2), failRecord("init_missing")]);
    process.exitCode = 1;
    break;
  case "fail-then-extra":
    emit([lines[0]!, failRecord("init_missing"), lines[1]!]);
    process.exitCode = 1;
    break;
  case "production-plugin":
    emit([serializeRecord({ ...records[0]!, counts: { ...countsFor("production"), plugins: 1 } } as ProbeRecord), ...lines.slice(1)]);
    break;
  case "pair-count-mismatch":
    emit([lines[0]!, serializeRecord({ ...records[1]!, counts: { ...countsFor("production"), tools: 4 } } as ProbeRecord), ...lines.slice(2)]);
    break;
  case "hang-after-sequence":
    emit(lines);
    lingerForever();
    break;
  case "fail-then-hang":
    emit([...lines.slice(0, 2), failRecord("init_missing")]);
    lingerForever();
    break;
  case "env-check": {
    // Darwin may add this key after exec. The parent test separately checks the exact env given to spawn.
    const keys = Object.keys(process.env).sort();
    const expected = ["HOME", "PATH", "TMPDIR"];
    if (process.platform === "darwin" && process.env.__CF_USER_TEXT_ENCODING !== undefined) expected.push("__CF_USER_TEXT_ENCODING");
    const tmp = process.env.TMPDIR;
    if (JSON.stringify(keys) === JSON.stringify(expected) && tmp && process.env.HOME === tmp) emit(lines);
    else process.exitCode = 1;
    break;
  }
  case "hang-silent":
    lingerForever();
    break;
  case "pipe-holder": {
    // A same-group grandchild keeps fd 1 and fd 2 open after the driver itself exits cleanly.
    spawn(process.execPath, ["-e", "setTimeout(() => {}, 30000)"], { stdio: "inherit" }).unref();
    emit(lines);
    break;
  }
  default:
    process.exit(4);
}
