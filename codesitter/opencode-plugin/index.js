import { Plugin } from "@opencode/plugin";
import { existsSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { changedFilesFromTool, updateProjectIndexes } from "./freshness.js";

const pluginDirectory = dirname(fileURLToPath(import.meta.url));

function codesitterBinary() {
  const bundled = join(pluginDirectory, "..", "golang", "codesitter");
  return existsSync(bundled) ? bundled : "codesitter";
}

export async function setup(ctx) {
  const directory = ctx?.location?.directory ?? process.cwd();
  const registration = await ctx.tool.hook("execute.after", async ({ tool, input, status }) => {
    const changes = changedFilesFromTool({ tool, input, status });
    if (!changes.length) return;
    try {
      await updateProjectIndexes({
        changes,
        baseDirectory: directory,
        binary: codesitterBinary(),
        onError: (message) => console.error(message),
      });
    } catch (error) {
      // Keeping the index fresh must never turn a successful edit into a failure.
      console.error(`codesitter index freshness hook failed: ${String(error?.message ?? error)}`);
    }
  });
  return async () => {
    await registration.dispose();
  };
}

export default Plugin.define({ id: "codesitter-index-freshness", setup });
