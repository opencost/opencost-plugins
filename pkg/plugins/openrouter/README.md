# OpenRouter plugin

Brings daily [OpenRouter](https://openrouter.ai) credit spend into OpenCost, by workspace, model and
upstream provider. It reads `GET /api/v1/activity`.

## Setup

Create `openrouter_config.json`. The file name may contain only one underscore.

```json
{"openrouter_management_key": "<your management key>", "log_level": "info"}
```

- Put it in the plugin config directory, by default `/opt/opencost/plugin/config`.
- Put the binary in the plugin executable directory, by default `/opt/opencost/plugin/bin`. It must
  be named `openrouter.ocplugin.<os>.<arch>`, for example `openrouter.ocplugin.linux.amd64`.
- Set `CUSTOM_COST_ENABLED=true` on OpenCost.

## The key

It must be a [management key](https://openrouter.ai/docs/guides/overview/auth/management-api-keys).
An ordinary inference key gets a 403. A workspace-scoped key needs `activity:read`, sees only its own
workspace and leaves out older activity that has no workspace. The config file holds the key, so
store it as a Kubernetes Secret.

## What you can group by

| Question | Where |
|---|---|
| OpenRouter against other tools | Domain |
| Spend per workspace | Account Name (shows the workspace ID) |
| Spend per model | Resource Name |
| Spend per provider and model | Provider ID |
| Spend per provider | API only: `aggregate=description` |

## Your own provider keys (BYOK)

Spend on your own provider keys is not counted as cost: you pay it to the upstream provider, whose
bill or plugin already reports it. For each day that has some, the plugin logs the amount at `info`.

## Limits

- Daily costs only, for completed UTC days, in the last 30 days.
- OpenRouter's Activity page groups days by your browser's time zone, so its daily totals can differ
  from these. To compare them, set the browser to UTC, for example under Sensors in Chrome DevTools.
- "Today" and "Last 24h" in the OpenCost UI can be empty. Use "Last 7 days".
- Yesterday can take up to a day to appear, because OpenCost reads again every 24 hours from the time
  it started.
- If OpenRouter was unreachable when OpenCost started, days older than a week
  (`CUSTOM_COST_QUERY_WINDOW_DAYS`, 7 by default) stay missing until OpenCost restarts. The log shows
  one error per missing day.
- Costs are credits spent. Anything OpenRouter charges outside the `usage` field is not included.
- Tokens are prompt plus completion tokens. Reasoning tokens are not added to them. Usage that costs
  no credits (free models, BYOK) is not shown at all, tokens included.
- A day with data the plugin cannot trust, such as a negative cost, is logged as an error and left
  out rather than reported wrongly.

## Running the live test

This sends about 37 requests to OpenRouter and prints your daily spend. It asks for the management
key without echoing it.

```sh
cd pkg/plugins/openrouter
(
  printf 'Management key: '; read -rs OPENROUTER_MANAGEMENT_KEY; echo
  export OPENROUTER_MANAGEMENT_KEY
  go test ./cmd/main -run '^TestLiveActivity$' -count=1 -v -timeout 30m
)
```
