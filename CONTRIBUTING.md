# Contributing to OpenCost Plugins

Thanks for helping to improve the OpenCost plugins. This repository follows the
[OpenCost contributing guide](https://github.com/opencost/opencost/blob/develop/CONTRIBUTING.md):
the community channels, code review standards and governance described there apply
here too. This file covers what is specific to the plugins.

Questions are welcome in [#opencost](https://cloud-native.slack.com/archives/C03D56FPD4G)
on [CNCF Slack](https://slack.cncf.io/).

To write a new plugin, start with [Creating a new plugin](README.md#creating-a-new-plugin)
in the README.

## Workflow

- [Fork](https://docs.github.com/en/get-started/quickstart/fork-a-repo) this repository and work on a branch in your fork.
- Open a pull request against `main` and fill in the pull request template.
- Link the issue that the pull request fixes, for example `Fixes #123`.

## Certificate of Origin (DCO)

By contributing to this project, you certify that your contribution was created in
whole or in part by you and that you have the right to submit it under the
project's open source license, as set out in the
[Developer Certificate of Origin](https://developercertificate.org/).

Every commit must carry a `Signed-off-by` line with the name and email address of
its author. `git commit -s` adds it:

```sh
git commit -s -m "fix(datadog): describe the change"
```

## Building and testing a plugin

Each plugin is its own Go module under `pkg/plugins/<plugin>`. Shared configuration
helpers are in `pkg/common`, and the integration test harness is in `pkg/test`.

You need Go, at least the version in the plugin's `go.mod`, and
[just](https://github.com/casey/just) to use the `justfile` recipes.

To test and build one plugin:

```sh
cd pkg/plugins/<plugin>
go test ./...
go vet ./...
CGO_ENABLED=0 go build -o ../../../build/<plugin>.ocplugin ./cmd/main
```

To do the same for every plugin, the way CI does:

```sh
just test-all-plugins    # go test and go vet in each plugin module
just build-all-plugins   # runs the tests, then builds every plugin for
                         # linux and darwin, amd64 and arm64, into build/
```

Add or update unit tests for new behaviour and bug fixes, next to the code or in
the plugin's `tests/` directory. Each plugin's `cmd/validator` checks the plugin's
output in the integration test run; update it when you change what the plugin
returns.

## AI-assisted contributions

You may use AI tools, such as coding assistants and agents, to help with a
contribution. The
[OpenCost policy](https://github.com/opencost/opencost/blob/develop/CONTRIBUTING.md)
applies. In short:

- **Disclose it.** In the pull request description, say which tool you used and
  what it did, for example "wrote the tests" or "drafted the whole change". Add a
  trailer to each commit that a tool helped to write, for example
  `Assisted-by: <tool and model>` or `Co-authored-by: <tool> <email>`. Do not put
  links to AI sessions or conversations in commit messages or pull request
  descriptions.
- **You are accountable for the change.** You must understand every line of it,
  test it as described in [Building and testing a plugin](#building-and-testing-a-plugin),
  and answer review questions yourself.
- **The DCO sign-off is yours.** Only a person can certify the
  [Certificate of Origin](#certificate-of-origin-dco). The `Signed-off-by` line names
  you, the human author, and by signing off you certify the whole change, including
  the parts that a tool wrote. Do not add a sign-off that names a tool.

### Reviewing AI-assisted changes

Reviewers hold AI-assisted changes to the same standards as any other change. They
also check that:

- the pull request says how AI was used, and commits that a tool helped to write
  carry a trailer;
- the change stays within the scope of its issue, without unrelated edits;
- functions, APIs, configuration options and dependencies that the change uses exist;
- tests exercise the new behaviour, and the testing described in the pull request
  was actually run;
- the author can explain the change when asked.
