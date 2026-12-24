# Speedtest: AI developer guidance

Apply the Workspaces root `AGENTS.md` and `JOOservices/AGENTS.md` first. This file adds project rules.

## What this is
Agents on nodes run scheduled speed tests and report to a command center that stores results, tracks each node's public IP and location, and serves a web UI. Read `README.md` and `docs/ui-decisions.md`. The approved UI preview is in `ui/`; keep it working in demo mode.

## Rules
- **Done means Done:** follow [`docs/definition-of-done.md`](docs/definition-of-done.md) exactly. Any open issue, including a UI or UX issue, means the ticket is not finished. Attach evidence for each item in your completion comment.
- Stack: Go 1.27 (native), PostgreSQL (shared Workspaces service), plain HTML/CSS/JS for the UI with no build step. Add a dependency only when justified in the ticket comment.
- Nodes are independent. A node knows its own configuration only; never add a WAN or load-balancer concept to the data model.
- Configuration comes from `.env` with documented defaults in `.env.example`. Never hard-code a service address and never print or commit a secret.
- Databases: use only the disposable database owned by the registered ticket worktree. From the worktree root, run `"${WORKSPACES_ROOT:-$HOME/Workspaces}/scripts/dev/guard"` before migration, seeding, or tests. Continue only after exit 0 and the `tree <name>: ok` registration report. A fresh unregistered checkout was refused with exit 9. The worktree `.env` supplies `SPEEDTEST_DB_*` for tests. The application reads `APP_ENV` and the database settings independently of the workspace.
- Work in a ticket worktree from the latest `develop`. Run the Sonar and Gitleaks scans before every push.
- For every delivery candidate, including after a merge or review fix, run `scripts/verify-final.sh` from the clean ticket worktree. Use it for queued checks too. It runs quick checks, requires lint and the API matrix on that commit, then invokes the full Workspace gate. See `docs/development.md`.
- Jira content and code comments are English. Record progress and verification in Jira comments, not in the description.
- Do not define or activate sub-agents.
