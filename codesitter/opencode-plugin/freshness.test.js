import assert from "node:assert/strict";
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import {
  buildIndexArgs,
  changedFilesFromTool,
  planIndexTargets,
  resolveProjectRoot,
  updateProjectIndexes,
} from "./freshness.js";

test("extracts changed and deleted paths from edit, write, and apply_patch", () => {
  assert.deepEqual(changedFilesFromTool({ tool: "edit", input: { filePath: "a.ts" }, status: "completed" }), [{ path: "a.ts", deleted: false }]);
  assert.deepEqual(changedFilesFromTool({ tool: "write", input: { path: "b.go" }, status: "completed" }), [{ path: "b.go", deleted: false }]);
  assert.deepEqual(changedFilesFromTool({ tool: "edit", input: { filePath: "a.ts" }, status: "error" }), []);
  assert.deepEqual(changedFilesFromTool({ tool: "read", input: { filePath: "a.ts" }, status: "completed" }), []);
  assert.deepEqual(changedFilesFromTool({
    tool: "apply_patch",
    input: { patchText: "*** Begin Patch\n*** Update File: src/a.ts\n*** Delete File: src/old.ts\n*** Add File: src/new.ts\n*** End Patch\n" },
    status: "completed",
  }), [
    { path: "src/a.ts", deleted: false },
    { path: "src/old.ts", deleted: true },
    { path: "src/new.ts", deleted: false },
  ]);
});

test("resolves nearest indexed project and plans targeted file inputs", () => {
  const root = mkdtempSync(join(tmpdir(), "codesitter-plugin-"));
  try {
    mkdirSync(join(root, ".codesitter"));
    mkdirSync(join(root, "src"));
    writeFileSync(join(root, ".codesitter", "index.db"), "");
    writeFileSync(join(root, "src", "a.ts"), "export function a() {}\n");
    writeFileSync(join(root, "README.md"), "docs\n");

    const file = join(root, "src", "a.ts");
    const deleted = join(root, "src", "old.ts");
    assert.equal(resolveProjectRoot(file, root), root);
    assert.equal(resolveProjectRoot(join(tmpdir(), "unindexed.ts"), root), null);

    const targets = planIndexTargets({
      changes: [
        { path: file, deleted: false },
        { path: deleted, deleted: true },
        { path: join(root, "README.md"), deleted: false },
      ],
      baseDirectory: root,
    });
    assert.equal(targets.size, 1);
    const target = targets.get(root);
    assert.deepEqual([...target.files], ["src/a.ts"]);
    assert.deepEqual([...target.deleted], ["src/old.ts"]);
    assert.deepEqual(buildIndexArgs(target), [
      "index", "--path", root, "--force",
      "--file", "src/a.ts",
      "--deleted", "src/old.ts",
      "--json",
    ]);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("runs one targeted update per project and reports failures without throwing", async () => {
  const root = mkdtempSync(join(tmpdir(), "codesitter-plugin-"));
  try {
    mkdirSync(join(root, ".codesitter"));
    writeFileSync(join(root, ".codesitter", "index.db"), "");
    writeFileSync(join(root, "a.ts"), "export const a = 1\n");
    writeFileSync(join(root, "b.ts"), "export const b = 2\n");

    const calls = [];
    const errors = [];
    const reports = await updateProjectIndexes({
      changes: [
        { path: join(root, "a.ts"), deleted: false },
        { path: join(root, "b.ts"), deleted: false },
      ],
      baseDirectory: root,
      binary: "codesitter-test",
      spawnProcess: async (call) => {
        calls.push(call);
        return { ok: false, code: 1, stdout: "", stderr: "locked" };
      },
      onError: (message) => errors.push(message),
    });
    assert.equal(calls.length, 1);
    assert.equal(calls[0].binary, "codesitter-test");
    assert.deepEqual(calls[0].args, [
      "index", "--path", root, "--force",
      "--file", "a.ts", "--file", "b.ts",
      "--json",
    ]);
    assert.equal(reports.length, 1);
    assert.equal(reports[0].ok, false);
    assert.equal(errors.length, 1);
    assert.match(errors[0], /locked/);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("serializes updates to the same project root", async () => {
  const root = mkdtempSync(join(tmpdir(), "codesitter-plugin-"));
  try {
    mkdirSync(join(root, ".codesitter"));
    writeFileSync(join(root, ".codesitter", "index.db"), "");
    const order = [];
    let active = 0;
    let maxActive = 0;
    const spawnProcess = async ({ args }) => {
      active++;
      maxActive = Math.max(maxActive, active);
      order.push(args.find((value, index) => args[index - 1] === "--file"));
      await new Promise((resolve) => setTimeout(resolve, 10));
      active--;
      return { ok: true, code: 0, stdout: "", stderr: "" };
    };

    writeFileSync(join(root, "one.ts"), "export const one = 1\n");
    writeFileSync(join(root, "two.ts"), "export const two = 2\n");
    await Promise.all([
      updateProjectIndexes({ changes: [{ path: join(root, "one.ts"), deleted: false }], baseDirectory: root, spawnProcess }),
      updateProjectIndexes({ changes: [{ path: join(root, "two.ts"), deleted: false }], baseDirectory: root, spawnProcess }),
    ]);
    assert.equal(maxActive, 1);
    assert.deepEqual(order, ["one.ts", "two.ts"]);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
