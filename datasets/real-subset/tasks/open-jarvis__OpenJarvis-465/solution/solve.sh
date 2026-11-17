#!/bin/bash
set -euo pipefail

REPO_DIR="$PWD"
if [ ! -d "$REPO_DIR/.git" ]; then
    for _d in /testbed /app /workspace /repo; do
        if [ -d "$_d/.git" ]; then REPO_DIR="$_d"; break; fi
    done
fi
if [ ! -d "$REPO_DIR/.git" ]; then
    echo "Unable to locate repository from $PWD" >&2
    exit 1
fi
cd "$REPO_DIR"

cat > /tmp/solution_patch.diff << '__SOLUTION__'
diff --git a/src/openjarvis/cli/agent_cmd.py b/src/openjarvis/cli/agent_cmd.py
index 83ae51b6f..15de4510e 100644
--- a/src/openjarvis/cli/agent_cmd.py
+++ b/src/openjarvis/cli/agent_cmd.py
@@ -88,7 +88,13 @@ def list_agents() -> None:
             )
         console.print(table)
     except Exception as exc:
-        console.print(f"[red]Error: {exc}[/red]")
+        # Escape the dynamic exception text: Rich re-parses console.print
+        # arguments as markup, so an exception message containing "[...]"
+        # raises a secondary MarkupError (see #297). Keep the static
+        # "Error:" label styled; render the message literally.
+        from rich.markup import escape
+
+        console.print(f"[red]Error:[/red] {escape(str(exc))}")
 
 
 @agent.command("create")

__SOLUTION__

git apply --verbose /tmp/solution_patch.diff || patch --fuzz=5 -p1 -i /tmp/solution_patch.diff
