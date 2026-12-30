# Integration tests


1. Install `bats` https://bats-core.readthedocs.io/en/stable/installation.html

2. Install `kind` https://kind.sigs.k8s.io/

3. Run the tests:
```
bats tests/
bats tests/custom-network
```

Each suite creates a kind cluster with a fixed name starting with `ccm-kind`
and writes its kubeconfig under the suite's `_artifacts` directory.

Only one run of a suite can be in progress at a time.

The suite starts its own `cloud-provider-kind` with `--clusters` set to its
cluster. If you keep a `cloud-provider-kind` running for your own clusters,
start it with `--clusters` naming those clusters so it leaves the test clusters
alone.
