# Vendored front-end files

- `patternfly/`: PatternFly 6.7.0 (MIT), the design system of the OpenShift
  console, taken from the published `@patternfly/patternfly@6.7.0` package.
  Kept: `patternfly.min.css`, the six Red Hat variable fonts the stylesheet
  names (`assets/fonts`), the icon font (`assets/pficon`) and Font Awesome's
  solid font (`assets/fonts/webfonts/fa-solid-900.woff2`, the side menu's
  icons; the stylesheet's own `@font-face` names it). Left out:
  `patternfly-addons.css`, `patternfly-charts.css` (add when a page needs
  them) and the other Font Awesome files, which no page uses.
- The relative layout (`assets/...`) is what the stylesheet's `url()` expects.
- Licences: see `NOTICE`.
- To update: replace the files from the new package version, run
  `go test ./internal/portal/`, and change the version here, in `NOTICE` and
  in the decision row of `docs/architecture.md`.
