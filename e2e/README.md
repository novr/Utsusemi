# Manual E2E

Manual Tart / GitHub checks (not CI gates). State dirs under `e2e/.state*` (e.g. `.state`, `.state-ondemand`, `.state-ondemand-hosted`) are gitignored.

## `action_cache`

[`config.yaml`](config.yaml) + [`.github/workflows/e2e.yaml`](../.github/workflows/e2e.yaml) on `novr/Utsusemi` (label `utsusemi-e2e`).

```bash
CFG=e2e/config.yaml
utsusemi configure token --config "$CFG" --repo novr/Utsusemi
utsusemi run --config "$CFG" --log
gh workflow run e2e.yaml --repo novr/Utsusemi
gh run watch --repo novr/Utsusemi
```

## `pool_mode: on_demand`

[`ondemand-config.yaml`](ondemand-config.yaml): org **`novrd`**, `pool_mode: on_demand`, label `utsusemi-ondemand-e2e`.

Workflows run from private repo **[`novrd/utsusemi-e2e`](https://github.com/novrd/utsusemi-e2e)** (not `novr/Utsusemi`). Runner group **Default** must allow that repository.

PAT in Keychain (`utsusemi-credential-e2e`) needs **novrd** org runner and scale set admin (fine-grained: Self-hosted runners read/write, or classic `admin:org`).

```bash
REPO_ROOT=/path/to/Utsusemi
CFG="$REPO_ROOT/e2e/ondemand-config.yaml"

printf '%s' "$GITHUB_PAT" | utsusemi configure token --config "$CFG" --force
utsusemi run --config "$CFG" --log
utsusemi status --config "$CFG"    # scale_set: connected

gh workflow run ondemand-e2e.yaml --repo novrd/utsusemi-e2e -f scenario=single
gh run watch --repo novrd/utsusemi-e2e
```

`scenario`: `single`, `parallel`, `sleep`.

`utsusemi clean --config "$CFG"` removes VMs, runners, and the host scale set registration.

### `hosted_app` + `on_demand`

Same org / runner-group / workflow targets as above. Use [`ondemand-hosted-config.yaml`](ondemand-hosted-config.yaml) (separate `state_dir` and Keychain service from the PAT file). The broker must expose `POST /v1/scaleset/registration-token`. When testing unreleased CLI/broker API changes, deploy or restart the broker (`deploy/oracle/` or local `utsusemi broker`) before running a locally built agent.

`configure app` refuses to run when an existing config still has `registration.mode: github_pat`. Either start from `ondemand-hosted-config.yaml`, or `utsusemi configure edit` and set `registration.mode: hosted_app` (and `broker_url`) before `configure app`.

```bash
REPO_ROOT=/path/to/Utsusemi
CFG="$REPO_ROOT/e2e/ondemand-hosted-config.yaml"

./bin/utsusemi configure app --config "$CFG" --org novrd
./bin/utsusemi validate --config "$CFG"
./bin/utsusemi doctor --config "$CFG"   # credential: hosted_app; scale_set reachable

./bin/utsusemi run --config "$CFG" --log
gh workflow run ondemand-e2e.yaml --repo novrd/utsusemi-e2e -f scenario=single
```

Trust boundary: same as README Broker **`on_demand` trust boundary**.