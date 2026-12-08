---
name: filesystem-search
description: Choose a bounded filesystem search method after a slow shell scan.
---

# Faster filesystem search

Use `rg` on a known path. It respects `.gitignore` and is usually faster than a
recursive `find`, `grep` or `locate` scan. For an unknown location across
hosts, use the authorized GrepMesh `search` or `find_paths` operation and keep
the path and result budget bounded.
