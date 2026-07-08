# Recommendations

- Run AgentLoop in a **separate user account** — the agent has shell
  access inside the worker Pod.
- Set `usernames:` conservatively; it is the trust boundary.
- Keep coding prompts at `concurrency: 1` and prefer letting normal PR
  review / auto-merge handle conflicts.
- Wire up webhooks; keep `--interval=1h` as a backstop.
