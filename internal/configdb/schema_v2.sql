-- configdb schema v2: persist the acpx-config alongside the config.yaml columns
-- so the v2 cutover (issue #687) can remove the loops/ tree from the daemon
-- runtime path. The column stores the raw YAML text — the daemon parses it
-- with internal/agent.ParseConfig on load, and the k8s dispatcher writes it
-- verbatim to the shared PVC for the worker to read via --acpx-config.

ALTER TABLE repo ADD COLUMN acpx_config TEXT NOT NULL DEFAULT '';
