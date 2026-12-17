# Provider IonosCloud

`provider-upjet-ionoscloud` is a [Crossplane](https://crossplane.io/) provider that
is built using [Upjet](https://github.com/crossplane/upjet) code
generation tools and exposes XRM-conformant managed resources for the
IonosCloud API.

## Getting Started

Install the provider by using the following command after changing the image tag
to the [latest release](https://marketplace.upbound.io/providers/ionos-cloud/provider-upjet-ionoscloud):

```
cat <<EOF | kubectl apply -f -
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: provider-upjet-ionoscloud
spec:
  package: xpkg.upbound.io/ionos-cloud/provider-upjet-ionoscloud:v0.1.4
EOF
```

Or directly from the file:

```bash
kubectl apply -f examples/install.yaml
```

### For more details on installation and configuration see the [Quickstart guide](docs/Quickstart.md)

### Migration guides

| Resource   | Guide                                             |
|------------|---------------------------------------------------|
| PostgreSQL | [v1 to v2](docs/Migration-PostgreSQL-v1-to-v2.md) |
| MongoDB    | [v1 to v2](docs/Migration-MongoDB-v1-to-v2.md)    |

#### The API reference can be checked [here](https://marketplace.upbound.io/providers/ionos-cloud/provider-upjet-ionoscloud/latest).

### Activating only the managed resources you need

The provider supports Crossplane's [safe-start](https://docs.crossplane.io/latest/guides/disabling-unused-managed-resources/)
capability (Crossplane v2+). Crossplane installs its managed resources as `ManagedResourceDefinitions` and only creates
the CRDs of the activated ones; the provider starts a resource's controller once its CRD exists.

The Crossplane Helm chart activates every resource by default (`provider.defaultActivations: ["*"]`). To install only
what you use, install Crossplane with `--set provider.defaultActivations={}` and activate resources with a
[`ManagedResourceActivationPolicy`](https://docs.crossplane.io/latest/managed-resources/managed-resource-activation-policies/):

```yaml
apiVersion: apiextensions.crossplane.io/v1alpha1
kind: ManagedResourceActivationPolicy
metadata:
  name: ionoscloud
spec:
  activate:
    - datacenters.compute.m.ionoscloud.io
    - lans.compute.m.ionoscloud.io
    - "*.k8s.m.ionoscloud.io"
```

Names follow `<plural>.<group>`: namespaced kinds live in `<service>.m.ionoscloud.io`, cluster scoped kinds in
`<service>.ionoscloud.io`. An activated resource stays active, so upgrading an existing installation keeps all its CRDs.


## Developing

Run code-generation pipeline:
```console
make generate
```

Run against a Kubernetes cluster:

```console
make run
```

Build, push, and install:

```console
make all
```

Build binary:

```console
make build
```

## Report a Bug

For filing bugs, suggesting improvements, or requesting new features, please
open an [issue](https://github.com/ionos-cloud/provider-upjet-ionoscloud/issues).
