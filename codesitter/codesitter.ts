import { tool } from "@opencode-ai/plugin"

declare const Bun: {
  spawn(command: string[], options: { stdout: "pipe"; stderr: "pipe" }): {
    stdout: ReadableStream<Uint8Array>
    stderr: ReadableStream<Uint8Array>
    exited: Promise<number>
  }
}

declare global {
  interface ImportMeta {
    dir: string
  }
}

const intents = [
  "find_declarations",
  "find_references",
  "find_callers",
  "find_callees",
  "get_file_outline",
  "find_importers",
] as const

export default tool({
  description: "Preferred code-structure navigation tool: use CodeSitter for declarations, references, callers/callees, importers, and file outlines. Check status first and reuse the project index; only index when the index is missing or status reports missing languages/incomplete coverage. Queries return compact file:line:snippet text by default; set json for JSON, and use context, excludeTests, or globs to focus results. Use grep instead for literal text, UI labels, colors, CSS/style tokens, docs/configuration, external dependency source, git history, and command-output filtering.",
  args: {
    action: tool.schema.enum(["status", "index", "query"]).describe("codesitter command to run"),
    path: tool.schema.string().optional().describe("Project path. Defaults to the current opencode worktree or directory."),
    force: tool.schema.boolean().optional().describe("Allow indexing to run. Required by codesitter for index action."),
    lang: tool.schema.string().optional().describe("Comma-separated languages to index, for example: js,ts,tsx,go,java,rust,css,scss,sass"),
    files: tool.schema.string().array().optional().describe("Changed file paths for the index action, or additional outline files for get_file_outline. Relative to the project root."),
    deletedFiles: tool.schema.string().array().optional().describe("Deleted file paths relative to the project root for a targeted update."),
    intent: tool.schema.enum(intents).optional().describe("Query intent (first query argument). Valid intents: find_declarations, find_references, find_callers, find_callees, get_file_outline, find_importers. Required for query action."),
    symbol: tool.schema.string().optional().describe("Flag --symbol <name> placed after the intent; used by find_declarations, find_references, find_callers, and find_callees."),
    symbols: tool.schema.string().array().optional().describe("Additional --symbol operands for one batched query command. Use instead of, or alongside, symbol."),
    file: tool.schema.string().optional().describe("Flag --file <path> placed after the intent; used by get_file_outline."),
    module: tool.schema.string().optional().describe("Flag --module <name> placed after the intent; used by find_importers."),
    modules: tool.schema.string().array().optional().describe("Additional --module operands for one batched find_importers command."),
    limit: tool.schema.number().int().min(1).max(200).optional().describe("Maximum results per query (default 20, maximum 200)"),
    context: tool.schema.number().int().min(0).max(20).optional().describe("Query action: include N surrounding source lines per result (0-20)."),
    excludeTests: tool.schema.boolean().optional().describe("Query action: exclude test files from results."),
    globs: tool.schema.string().array().optional().describe("Query action: filter result files by glob; repeatable; leading ! excludes; matches basename or relative path."),
    json: tool.schema.boolean().optional().describe("Query action: return full JSON instead of compact text. Default false; status and index return JSON."),
  },
  async execute(args, context) {
    const projectPath = args.path || context.worktree || context.directory
    if (!projectPath) return JSON.stringify({ ok: false, error: { code: "INVALID_INPUT", detail: "path is required" } }, null, 2)

    const command: string[] = [args.action]
    if (args.action === "query") {
      if (!args.intent) return JSON.stringify({ ok: false, error: { code: "INVALID_INPUT", detail: "query action requires intent" } }, null, 2)
      command.push(args.intent)
    }

    command.push("--path", projectPath)
    if (args.action !== "query" || args.json) command.push("--json")

    if (args.action === "index") {
      if (args.force) command.push("--force")
      if (args.lang) command.push("--lang", args.lang)
      for (const file of args.files ?? []) command.push("--file", file)
      for (const file of args.deletedFiles ?? []) command.push("--deleted", file)
    }

    if (args.action === "query") {
      if (args.symbol) command.push("--symbol", args.symbol)
      for (const symbol of args.symbols ?? []) command.push("--symbol", symbol)
      if (args.file) command.push("--file", args.file)
      if (args.intent === "get_file_outline") {
        for (const file of args.files ?? []) command.push("--file", file)
      }
      if (args.module) command.push("--module", args.module)
      for (const module of args.modules ?? []) command.push("--module", module)
      if (args.limit) command.push("--limit", String(args.limit))
      if (args.context !== undefined) command.push("--context", String(args.context))
      if (args.excludeTests) command.push("--exclude-tests")
      for (const glob of args.globs ?? []) command.push("--glob", glob)
    }

    const codesitterBin = `${import.meta.dir}/golang/codesitter`
    const proc = Bun.spawn([codesitterBin, ...command], {
      stdout: "pipe",
      stderr: "pipe",
    })

    const [stdout, stderr] = await Promise.all([
      new Response(proc.stdout).text(),
      new Response(proc.stderr).text(),
    ])
    const exitCode = await proc.exited

    const output = stdout.trim()
    if (exitCode === 0 && output) return output

    let parsed: Record<string, unknown> = {}
    if (output) {
      try {
        const value: unknown = JSON.parse(output)
        if (value && typeof value === "object" && !Array.isArray(value)) {
          parsed = value as Record<string, unknown>
        }
      } catch {
        // Preserve invalid/plain output in the normalized error details below.
      }
    }
    const detail = [stderr.trim(), output && !Object.keys(parsed).length ? output : ""]
      .filter(Boolean)
      .join("\n") || "codesitter returned no output"
    const error = parsed.error && typeof parsed.error === "object"
      ? parsed.error
      : { code: "CODESITTER_ERROR", detail }

    return JSON.stringify(
      {
        ...parsed,
        ok: false,
        command: typeof parsed.command === "string" ? parsed.command : args.action,
        path: typeof parsed.path === "string" ? parsed.path : projectPath,
        exit_code: exitCode,
        message: typeof parsed.message === "string" ? parsed.message : "codesitter command failed",
        error,
      },
      null,
      2,
    )
  },
})
