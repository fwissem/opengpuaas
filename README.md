# DRA GPU Portal

DRA GPU Portal lets OpenShift users claim GPU slices through Kubernetes Dynamic Resource Allocation (DRA). It is a single Go module that produces two binaries, a controller built on controller-runtime and a web portal, shipped in one image. The target platform is OpenShift 5.0.1 (Kubernetes v1.36).

**Status: early development, not usable yet.**

## Development

Prerequisites:

- Go 1.27
- GNU make
- For end-to-end tests, a cluster that serves `resource.k8s.io/v1`

Dependencies are vendored, so building needs no network access.

```sh
make tools    # install pinned developer tools into ./bin
make generate # regenerate deepcopy code from the API types
make manifests # regenerate the CRD in deploy/base/crd
make verify   # gofmt, vet, staticcheck, govulncheck, unit tests, envtest
make build    # build bin/controller and bin/portal
make e2e      # end-to-end tests against the cluster in KUBECONFIG
```

`make help` lists all targets.

## Documentation

See [docs/architecture.md](docs/architecture.md).

## Licence

Apache License 2.0, see [LICENSE](LICENSE).
