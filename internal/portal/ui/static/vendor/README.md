# Vendored front-end files

- `patternfly/`: PatternFly 6.7.0 (MIT), the design system of the OpenShift
  console, taken from the published `@patternfly/patternfly@6.7.0` package.
  Kept: `patternfly.min.css`, the six Red Hat variable fonts the stylesheet
  names (`assets/fonts`) and the icon font (`assets/pficon`). Left out:
  `patternfly-addons.css`, `patternfly-charts.css` (add when a page needs
  them) and Font Awesome (`fa-solid-900.woff2`, which the stylesheet names
  but no page uses; the browser fetches it only for an element that uses it).
- The relative layout (`assets/...`) is what the stylesheet's `url()` expects.
- Licences: see `NOTICE`.
- To update: replace the files from the new package version, run
  `go test ./internal/portal/`, and change the version here, in `NOTICE` and
  in the decision row of `docs/architecture.md`.
