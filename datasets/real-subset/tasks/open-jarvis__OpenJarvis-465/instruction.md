jarvis agents list Traceback
### Description

Learning OpenJarvis on a Windows machine with WSL2. I was wondering what would happen on a clean reboot and listed the agents. This worked the first two times and listed the  "... My Assistant │ deep_research ...". I even used the ID to ask it questions which worked (jarvis agents ask b0e6dece007b "How can I contribute to the OpenJarvis Project"). I had not loaded the model (Gemma 4 31b) into Ollama (this was direct from an open WSL Ubuntu window). My alias for jarvis is 
jarvis() {
  cd "$OPENJARVIS_HOME" || return 1
  uv run jarvis "$@"
}

My config is terse
\# OpenJarvis configuration
\# Hardware: 13th Gen Intel(R) Core(TM) i9-13900K (32 cores, 62.6 GB RAM)
\# GPU: NVIDIA GeForce RTX 4090 (24.0 GB VRAM)
\# Full reference config: jarvis init --full

[engine]
default = "ollama"

[engine.ollama]
\# host = "http://localhost:11434"  # set to remote URL if engine runs elsewhere

[intelligence]
default_model = "gemma4:31b"

[agent]
default_agent = "simple"

[tools]
enabled = ["code_interpreter", "web_search", "file_read", "shell_exec"]

### Steps to Reproduce

1. Start an initial WSL Ubuntu shell
2. run "jarvis"
3. this will list the --help command
4. run "jarvis agents list"
5. this will list a table with one agent  b0e6dece007b │ My Assistant │ deep_research │ idle   │     0 │        0
6. run "jarvis agents ask b0e6dece007b "How are you""
7. this will respond after it loads and starts the model, GPU memory is utilized
8. run "ps  -aux|grep ollama" in another shell window
9. this will output two processes: 
10. ollama       196  0.0  0.3 3405152 220636 ?      Ssl  11:29   0:01 /usr/local/bin/ollama serve
11. ollama      1078 66.2  6.9 195616136 4544716 ?   Sl   12:39   5:25 /usr/local/bin/ollama runner --ollama-engine --model  usr/share/ollama/.ollama/models/blobs/sha256-280af6832eca23cb322c4dcc65edfea98a21b8f8ab07dc7553bd6f7e6e7a3313 --port 42291
12. run "jarvis agents ask b0e6dece007b "How can I contribute to the OpenJarvis Project""
13. This will respond
14. Wait a bit, until GPU memory frees
15. run the "ps  -aux|grep ollama" in another shell window and see only the one ollam process for the "serve"
16. run   "jarvis agents list" 
17. see Traceback

### Expected Behavior

Expected the table listing with one idle agent:  b0e6dece007b │ My Assistant │ deep_research │ idle   │     0 │        0

### Actual Behavior

Traceback

### Operating System

Linux

### Python Version

3.12

### Hardware

NVIDIA GPU

### Engine

Ollama

### Logs / Traceback

```shell
Traceback (most recent call last):
  File "/home/gru/projects/OpenJarvis/.venv/bin/jarvis", line 10, in <module>
    sys.exit(main())
             ^^^^^^
  File "/home/gru/projects/OpenJarvis/src/openjarvis/cli/__init__.py", line 122, in main
    cli()
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/click/core.py", line 1485, in __call__
    return self.main(*args, **kwargs)
           ^^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/click/core.py", line 1406, in main
    rv = self.invoke(ctx)
         ^^^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/click/core.py", line 1873, in invoke
    return _process_result(sub_ctx.command.invoke(sub_ctx))
                           ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/click/core.py", line 1873, in invoke
    return _process_result(sub_ctx.command.invoke(sub_ctx))
                           ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/click/core.py", line 1269, in invoke
    return ctx.invoke(self.callback, **ctx.params)
           ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/click/core.py", line 824, in invoke
    return callback(*args, **kwargs)
           ^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/src/openjarvis/cli/agent_cmd.py", line 91, in list_agents
    console.print(f"[red]Error: {exc}[/red]")
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/rich/console.py", line 1698, in print
    renderables = self._collect_renderables(
                  ^^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/rich/console.py", line 1558, in _collect_renderables
    self.render_str(
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/rich/console.py", line 1448, in render_str
    rich_text = render_markup(
                ^^^^^^^^^^^^^^
  File "/home/gru/projects/OpenJarvis/.venv/lib/python3.12/site-packages/rich/markup.py", line 167, in render
    raise MarkupError(
rich.errors.MarkupError: closing tag '[/red]' at position 65 doesn't match any open tag
```

## Interface

No new interfaces are introduced.
