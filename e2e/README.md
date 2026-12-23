# Manual E2E (`action_cache`)

Manual Tart / GitHub E2E for opt-in `action_cache` (not a CI gate). Uses [`config.yaml`](config.yaml) (`action_cache: true`, label `utsusemi-e2e`, `state_dir: e2e/.state`) and [`.github/workflows/e2e.yaml`](../.github/workflows/e2e.yaml).

From the repository root:

```bash
utsusemi configure token --config e2e/config.yaml --repo novr/Utsusemi
utsusemi run --config e2e/config.yaml --log
gh workflow run e2e.yaml --repo novr/Utsusemi
gh run watch --repo novr/Utsusemi
```

The workflow primes then restores across VM spawns and asserts a finalized entry exists under the guest mount (`utsusemi-action-cache`) so a GitHub cloud fallback cannot pass. Each job also requires process env `UTSUSEMI_ACTION_CACHE=1` with control path/addr vars unset.
