#!/bin/bash

set -eu

function setup_suite {
  export BATS_TEST_TIMEOUT=120
  # Define the name of the kind cluster
  export CLUSTER_NAME="ccm-kind-custom-network"

  export ARTIFACTS_DIR="$BATS_TEST_DIRNAME"/../../_artifacts-custom-network
  mkdir -p "$ARTIFACTS_DIR"
  rm -rf "$ARTIFACTS_DIR"/*

  # keep the test cluster out of ~/.kube/config so the suite does not switch
  # the current context of whoever runs it
  export KUBECONFIG="$ARTIFACTS_DIR/kubeconfig"

  # create custom docker network
  export KIND_EXPERIMENTAL_DOCKER_NETWORK=kind-static
  docker network rm "$KIND_EXPERIMENTAL_DOCKER_NETWORK" 2>/dev/null || true
  docker network create \
  --driver=bridge \
  --subnet=172.20.0.0/16 $KIND_EXPERIMENTAL_DOCKER_NETWORK

  # Clean up any leftover cluster from a previous run
  kind delete cluster --name "$CLUSTER_NAME" 2>/dev/null || true

  # create cluster
  kind create cluster \
  --name $CLUSTER_NAME           \
  -v7 --wait 1m --retain --config="$BATS_TEST_DIRNAME/../kind.yaml"

  # build & run cloud-provider-kind
  cd "$BATS_TEST_DIRNAME"/../.. && make
  nohup "$BATS_TEST_DIRNAME"/../../bin/cloud-provider-kind -v 2 --clusters "$CLUSTER_NAME" --enable-log-dumping --logs-dir "$ARTIFACTS_DIR" > "$ARTIFACTS_DIR"/ccm-kind.log 2>&1 &
  export CCM_PID=$!

  # test depend on external connectivity that can be very flaky
  sleep 5
}

function teardown_suite {
    kill "${CCM_PID:-}" 2>/dev/null || true
    kind export logs "$ARTIFACTS_DIR" --name "$CLUSTER_NAME"
    kind delete cluster --name "$CLUSTER_NAME"
    docker network rm "$KIND_EXPERIMENTAL_DOCKER_NETWORK"
}