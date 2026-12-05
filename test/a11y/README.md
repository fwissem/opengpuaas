# Accessibility check of the portal's pages (decision 43)

The unit tests render every page of the portal as a complete HTML file, in
both themes; this check opens each one in a headless browser, runs
[axe-core](https://github.com/dequelabs/axe-core) over it and refuses any
violation of impact `critical` or `serious`. The violations of every impact
go into a JSON report.

## Files

- `axe.min.js`: axe-core **4.14.1**, copied unchanged from the npm package
  `axe-core`. Copyright Deque Systems, Inc.; licensed under the Mozilla Public
  License 2.0, reproduced in `LICENSE-axe-core`. The file is used by the tests
  only: it is not embedded in any binary (the portal's `go:embed` directives
  are under `internal/portal/ui`), not copied into the image and never served.
- `run.mjs`: the Node runner. `node test/a11y/run.mjs <dir> --browser <path>
  [--node-modules <dir>]` opens every `.html` file of `<dir>` from the disk
  (the theme is the file's, `-dark` or `-light`), injects `axe.min.js`, writes
  `<dir>/a11y-report.json` (page, theme, violations with id, impact, help, the
  nodes' targets and HTML) and prints a summary by impact. Exit code 0 without
  a critical or serious violation, 1 with one, 2 when the tooling fails.
- `../../internal/portal/a11y_test.go`: `TestAccessibilityNoCriticalOrSeriousViolations`,
  behind the build tag `a11y`, renders the pages with the helper of
  `render_test.go` into a temp folder, runs `run.mjs` and reads the report.

## Running it

Playwright and a Chromium-based browser are not vendored: the check skips,
naming what is missing, where `node`, the Playwright module or the browser is
absent (CI has none of them). Locally:

```sh
make a11y
# or, with another browser or module folder:
A11Y_BROWSER="C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe" \
A11Y_NODE_MODULES=/path/to/node_modules \
go test -tags a11y -run TestAccessibility ./internal/portal/
```

The defaults are that browser path and `test/a11y/node_modules` (not
committed: run `npm install playwright` there, or point `A11Y_NODE_MODULES` at
a folder that has the module). The test prints the path of the report;
the rendered pages stay beside it. `go test ./...` without the tag does not
run the check.
