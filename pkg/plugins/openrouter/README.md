# OpenRouter plugin

Brings daily [OpenRouter](https://openrouter.ai) credit spend into OpenCost, by workspace, model and
upstream provider. It reads `GET /api/v1/activity`.

## Set up with Helm

You need a release of this repo newer than v0.0.16, which is the last one without this plugin, and
version 2.5.18 or later of the OpenCost chart. Older charts ignore these settings. The commands assume
that OpenCost is already installed, with `opencost` as both the release name and the namespace.

**1. Create an OpenRouter key that can only read activity.**

- Open [Management keys](https://openrouter.ai/settings/management-keys) and click **New key**.
- Set a name and an expiration.
- Under **Access level**, choose **Custom** and set **Activity** to **Read Only**.
- Create the key and copy it. OpenRouter shows it only once.

An ordinary OpenRouter API key does not work. In an organization, only an admin can create a key for
all of it. A key made inside a workspace reports only that workspace.

**2. Save the key in a Kubernetes Secret.** Create the Secret, unless you already have one for plugins:

```sh
kubectl create secret generic opencost-plugins --namespace opencost
```

Then add the key. This asks for it without showing it, and leaves other plugins' settings alone:

```sh
(
  printf 'Management key: '; read -rs KEY; echo
  printf '{"stringData":{"openrouter_config.json":"{\\"openrouter_management_key\\": \\"%s\\"}"}}' "$KEY" |
    kubectl patch secret opencost-plugins --namespace opencost --type merge --patch-file /dev/stdin
)
```

**3. Add this to your OpenCost values file**, then run your usual `helm upgrade`.

```yaml
plugins:
  enabled: true
  install:
    plugins: [openrouter]
  existingSecret: opencost-plugins
```

If you already use other plugins, list them all under `install.plugins` and put each one's
`<plugin>_config.json` in the same Secret. The chart takes either `existingSecret` or `configs`, not
both. To move from `configs`, save each plugin's settings as `<plugin>_config.json`, add
`--from-file=<plugin>_config.json` for each one when you create the Secret, and delete `configs` from
your values. Then delete the files, because they hold credentials.

**4. Check that it works.** Open **External Costs** in the OpenCost UI and choose "Last 7 days", or
ask the API:

```sh
kubectl port-forward --namespace opencost deployment/opencost 9003
```

Then, in a second terminal:

```sh
curl 'http://localhost:9003/customCost/total?window=7d&aggregate=domain'
```

The answer has an `openrouter` entry if you spent credits in that time. Spend from today appears after
the UTC day ends.

The chart keeps 15 days of daily costs. To load all 30 that OpenRouter has, also add:

```yaml
opencost:
  exporter:
    extraEnv:
      CUSTOM_COST_RESOLUTION_1D_RETENTION: "30"
```

## Set up without Helm

1. Create the key as above.
2. Save this as `openrouter_config.json` in the plugin config directory, by default
   `/opt/opencost/plugin/config`. Keep the name: OpenCost takes the plugin's name from it.

   ```json
   {"openrouter_management_key": "<your management key>", "log_level": "info"}
   ```

3. Download `openrouter.ocplugin.<os>.<arch>` from the
   [releases](https://github.com/opencost/opencost-plugins/releases) and make it executable. Put it in
   the plugin executable directory, by default `/opt/opencost/plugin/bin`.
4. Set `CUSTOM_COST_ENABLED=true` and start OpenCost. `PLUGIN_CONFIG_DIR` and `PLUGIN_EXECUTABLE_DIR`
   change the two directories.

## If something is wrong

Look in the log first:

```sh
kubectl logs --namespace opencost deployment/opencost -c opencost | grep openrouter
```

| What you see | What to do |
|---|---|
| The pod stays in `Init` and OpenCost does not start | Run `kubectl describe pod --namespace opencost`. Either the Secret is missing or in another namespace, or the plugin release is too old. |
| `status 401` or `status 403` | The key expired, was deleted, is an ordinary API key or cannot read activity. Create one as in step 1 and replace it as below. |
| No costs for "Today" or "Last 24h" | Use "Last 7 days". Only finished UTC days have costs. |
| Totals differ from OpenRouter's Activity page | The page groups days by your browser's time zone. Set the browser to UTC to compare, for example under Sensors in Chrome DevTools. |

To replace the key, run the second command of step 2 again and restart OpenCost with
`kubectl rollout restart --namespace opencost deployment/opencost`. The restart also loads the past
days again, which fills any gap.

## What you can group by

| Question | Breakdown in the UI |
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

- Daily costs only, for completed UTC days, in the last 30 days at most.
- Yesterday can take up to a day to appear, because OpenCost reads again every 24 hours from the time
  it started.
- If OpenRouter was unreachable when OpenCost started, days older than a week
  (`CUSTOM_COST_QUERY_WINDOW_DAYS`, 7 by default) stay missing until OpenCost restarts. The log shows
  one error per missing day. The retries can also hold up the other plugins at that start, for
  about 5 minutes with the chart's 15 days or 10 with 30, because OpenCost calls plugins one after
  another.
- The oldest day, 30 days ago, is left out without an error if OpenRouter no longer has it.
- Costs are credits spent. Anything OpenRouter charges outside the `usage` field is not included.
- Tokens are prompt plus completion tokens. Reasoning tokens are not added to them. Usage that costs
  no credits (free models, BYOK) is not shown at all, tokens included.
- A day with data the plugin cannot trust, such as a negative cost, is logged as an error and left
  out rather than reported wrongly.

## For developers

`cmd/main` turns activity into OpenCost costs, `openrouterplugin` wraps OpenRouter's Go SDK, and
`cmd/validator` checks the integration test's result.

Run the unit tests from the repo root. They need no key and no network:

```sh
./tools/run-tests ./pkg/plugins/openrouter/go.mod
```

Run the integration test against your own account. It needs some paid usage in the last 7 full UTC
days. When it passes, the only amount it can print is your BYOK spend. The temp folder is there because
the test can leave your key in it:

```sh
go work init ./pkg/common ./pkg/test ./pkg/plugins/openrouter
(
  export TMPDIR="$(mktemp -d)"; trap 'rm -rf "$TMPDIR"' EXIT INT TERM
  printf 'Management key: '; read -rs KEY; echo
  export OPENROUTER_CONFIG="{\"openrouter_management_key\": \"$KEY\"}"
  go run pkg/test/pkg/executor/main/main.go --plugins=openrouter
)
```

If you stop the test with Ctrl-C, run `pkill -f openrouter_config.json` too. Otherwise the plugin keeps
running, with your key in memory.

Delete `go.work` and `go.work.sum` when you are done. While they are there, the other plugins' unit
tests fail.

## For maintainers: the integration test account

The scheduled integration test needs an OpenRouter account that belongs to the project, not to a
contributor.

1. Create the account and add a small amount of credit.
2. Create a management key as in step 1 of the setup.
3. Create an ordinary API key with a low credit limit, and use it for a small paid request at least
   once a week. The test fails if the last 7 full UTC days cost nothing, and free models cost nothing.
4. Add the management key to this repo as the Actions secret `OPENROUTER_CONFIG`, in this form:
   `{"openrouter_management_key": "..."}`.
5. If `run-integration-tests.yaml` lists its secrets by name, add
   `OPENROUTER_CONFIG: ${{ secrets.OPENROUTER_CONFIG }}` to the test step.
6. Switch the "Run Integration Tests" workflow on if GitHub has disabled it for inactivity, then
   check the next run. The test runs every day and after each merge to `main`. When the key expires,
   repeat steps 2 and 4.
