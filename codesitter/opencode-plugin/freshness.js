import { spawn } from "node:child_process";
import { existsSync, statSync } from "node:fs";
import { dirname, isAbsolute, join, relative, resolve, sep } from "node:path";

const supportedExtensions = new Set([
  ".js", ".mjs", ".cjs",
  ".ts", ".tsx",
  ".go", ".java", ".rs",
  ".css", ".scss", ".sass",
]);

const queues = new Map();

function pathFromInput(input) {
  if (typeof input?.filePath === "string" && input.filePath.trim()) return input.filePath.trim();
  if (typeof input?.path === "string" && input.path.trim()) return input.path.trim();
  return undefined;
}

export function changedFilesFromTool({ tool, input, status }) {
  if (status !== "completed") return [];
  if (tool === "apply_patch" && typeof input?.patchText === "string") {
    return [...input.patchText.matchAll(/^\*\*\* (Add|Update|Delete) File: (.+)$/gm)].map((match) => ({
      path: match[2].trim(),
      deleted: match[1] === "Delete",
    }));
  }
  if (!["edit", "write", "delete"].includes(tool)) return [];
  const path = pathFromInput(input);
  if (!path) return [];
  return [{ path, deleted: tool === "delete" }];
}

export function isSupportedSourcePath(path) {
  const lower = path.toLowerCase();
  for (const extension of supportedExtensions) {
    if (lower.endsWith(extension)) return true;
  }
  return false;
}

export function resolveProjectRoot(filePath, baseDirectory) {
  const absolutePath = isAbsolute(filePath) ? resolve(filePath) : resolve(baseDirectory, filePath);
  let current = dirname(absolutePath);
  while (true) {
    if (existsSync(join(current, ".codesitter", "index.db"))) return current;
    const parent = dirname(current);
    if (parent === current) return null;
    current = parent;
  }
}

export function planIndexTargets({ changes, baseDirectory }) {
  const targets = new Map();
  for (const change of changes) {
    if (!change?.path) continue;
    const absolutePath = isAbsolute(change.path) ? resolve(change.path) : resolve(baseDirectory, change.path);
    const root = resolveProjectRoot(absolutePath, baseDirectory);
    if (!root) continue;
    const relPath = relative(root, absolutePath);
    if (!relPath || relPath === ".." || relPath.startsWith(`..${sep}`) || isAbsolute(relPath)) continue;
    const normalized = relPath.split(sep).join("/");
    if (!isSupportedSourcePath(normalized)) continue;

    let deleted = Boolean(change.deleted);
    if (!deleted) {
      try {
        const stat = statSync(absolutePath);
        if (!stat.isFile()) continue;
      } catch {
        deleted = true;
      }
    }

    let target = targets.get(root);
    if (!target) {
      target = { root, files: new Set(), deleted: new Set() };
      targets.set(root, target);
    }
    if (deleted) {
      target.files.delete(normalized);
      target.deleted.add(normalized);
    } else {
      target.deleted.delete(normalized);
      target.files.add(normalized);
    }
  }
  return targets;
}

export function buildIndexArgs({ root, files, deleted }) {
  const args = ["index", "--path", root, "--force"];
  for (const file of files) args.push("--file", file);
  for (const file of deleted) args.push("--deleted", file);
  args.push("--json");
  return args;
}

export function runCodesitter({ binary, args, timeoutMs = 15000 }) {
  return new Promise((resolveResult) => {
    let child;
    try {
      child = spawn(binary, args, { shell: false, stdio: ["ignore", "pipe", "pipe"] });
    } catch (error) {
      resolveResult({ ok: false, code: -1, stdout: "", stderr: String(error?.message ?? error) });
      return;
    }
    let stdout = "";
    let stderr = "";
    const limit = (current, chunk) => (current + chunk.toString()).slice(0, 4096);
    child.stdout.on("data", (chunk) => { stdout = limit(stdout, chunk); });
    child.stderr.on("data", (chunk) => { stderr = limit(stderr, chunk); });
    const timeout = setTimeout(() => child.kill(), timeoutMs);
    child.once("error", (error) => {
      clearTimeout(timeout);
      resolveResult({ ok: false, code: -1, stdout, stderr: String(error?.message ?? error) });
    });
    child.once("close", (code) => {
      clearTimeout(timeout);
      resolveResult({ ok: code === 0, code: code ?? -1, stdout, stderr });
    });
  });
}

export async function updateProjectIndexes({
  changes,
  baseDirectory,
  binary = "codesitter",
  spawnProcess = runCodesitter,
  timeoutMs,
  onError = () => {},
}) {
  const targets = planIndexTargets({ changes, baseDirectory });
  const reports = [];
  for (const target of targets.values()) {
    const args = buildIndexArgs(target);
    const previous = queues.get(target.root) ?? Promise.resolve();
    const next = previous.catch(() => {}).then(async () => {
      try {
        const result = await spawnProcess({ binary, args, timeoutMs });
        if (!result.ok) {
          onError(`codesitter targeted update failed for ${target.root}: ${result.stderr || `exit ${result.code}`}`);
        }
        return { root: target.root, args, ...result };
      } catch (error) {
        onError(`codesitter targeted update failed for ${target.root}: ${String(error?.message ?? error)}`);
        return { root: target.root, args, ok: false, code: -1, stdout: "", stderr: String(error?.message ?? error) };
      }
    });
    queues.set(target.root, next);
    try {
      reports.push(await next);
    } finally {
      if (queues.get(target.root) === next) queues.delete(target.root);
    }
  }
  return reports;
}
