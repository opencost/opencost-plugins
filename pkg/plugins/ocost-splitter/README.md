# ocost-splitter

A custom cost source that takes the shared and unattributed pool (control plane,
ingress, monitoring, cross-namespace transfer) and splits it across the
namespaces that ran work in the window, using one of four written split methods.

## What it emits, and how to read it

The rows are a **re-attribution view** of the shared pool, not additional spend.

The shared namespaces are still present in the allocation data OpenCost ingests
directly. These rows restate that money as per-namespace shares so a team can
see its share of shared cost next to its attributed cost. **Do not add these rows
to allocation totals**, and do not put them in the same dashboard slot: summing
both bills the shared pool twice.

Every response envelope carries this in machine-readable form:

```json
{
  "metadata": {
    "split_rule": "written and signed",
    "cost_view": "re-attribution",
    "sum_with_allocation": "false"
  }
}
```

Key on `cost_view` or `sum_with_allocation` rather than assuming. The row
`Description` also names the method and the pool.

## Configuration

```json
{
  "opencost_api_address": "http://opencost.opencost:9003",
  "split_method": "proportional",
  "shared_namespaces": ["kube-system", "monitoring", "ingress-nginx"],
  "weights_file": "/etc/opencost/ocost-splitter/weights.csv",
  "currency": "USD",
  "log_level": "info"
}
```

| Field | Default | Notes |
|---|---|---|
| `opencost_api_address` | `http://opencost.opencost:9003` | The OpenCost API the plugin queries. |
| `split_method` | `proportional` | One of the four written methods. Validated at startup. |
| `shared_namespaces` | `kube-system`, `monitoring`, `ingress-nginx` | Whose total cost forms the pool. |
| `weights_file` | empty | CSV `namespace,weight`, used by the weighted method only. |
| `currency` | `USD` | FOCUS billing currency. Goes on the response envelope and in the row description. |
| `log_level` | `info` | `debug`, `info`, `warn`, `error`. Applied at startup. |

An unknown `split_method` or `log_level` fails at startup rather than on every
window.

## Split methods

| Method | Behaviour |
|---|---|
| `proportional` | Each namespace's own total cost as the share of attributed cost. The scheduler-reserved view: whoever caused the work pays. |
| `equal` | Pool divided evenly. A defensible default where capacity, not spend, is shared. |
| `weighted` | Pool split by weights from the CSV: revenue share, headcount, or anything finance has agreed in writing. A namespace missing from the file, or with a non-positive weight, carries no share. |
| `none` | Baseline. Nothing is split: one row carries the whole pool. Useful to show what splitting changes. |

## Allocation data

The plugin queries `/allocation?window=...&aggregate=namespace&accumulate=true`
and parses the response as OpenCost actually returns it: `data` is a list of maps
keyed by allocation name, because `AllocationSet.MarshalJSON` marshals
`map[string]*Allocation`.

`__idle__` and `__unallocated__` are dropped during parsing. They are not
namespaces: idle capacity belongs to nobody, and unattributed cost has no owner.
Keeping them as targets would hand a share of the pool to something no team
owns.

## Tests

```
go test ./tests/
```

The stub serves the real response shape and drives the whole path, so the parser
is exercised against data a live OpenCost would return, not against a fixture
shaped the way the code happens to read.