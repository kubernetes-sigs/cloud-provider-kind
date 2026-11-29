#!/usr/bin/env bats

wait_for_gateway_condition() {
    local name="$1" ctype="$2" want="$3" timeout="${4:-60}"
    local got i
    for ((i = 0; i < timeout; i++)); do
        got=$(kubectl get gateway "$name" \
            -o "jsonpath={.status.conditions[?(@.type==\"$ctype\")].status}" 2>/dev/null)
        [[ "$got" == "$want" ]] && return 0
        sleep 1
    done
    echo "Timeout after ${timeout}s: gateway/$name condition $ctype never reached $want (last: '$got')" >&2
    return 1
}

# wait_no_pods returns once no pods match the selector. kubectl delete of a
# Deployment is background-cascaded, so leftover pods from a previous test can
# still be terminating when the next test waits on the same labels.
wait_no_pods() {
    local selector="$1" i
    for ((i = 0; i < 60; i++)); do
        [[ -z $(kubectl get pods -l "$selector" -o name --no-headers 2>/dev/null) ]] && return 0
        sleep 1
    done
    echo "Timeout waiting for pods with $selector to be gone" >&2
    kubectl get pods -l "$selector" >&2 || true
    return 1
}

# ---------------------------------------------------------------------------

@test "Gateway with infrastructure is neither Accepted nor Programmed" {
    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-params
spec:
  gatewayClassName: cloud-provider-kind
  infrastructure:
    parametersRef:
      group: example.com
      kind: Config
      name: my-config
  listeners:
  - name: http
    port: 80
    protocol: HTTP
EOF

    wait_for_gateway_condition test-gw-params Accepted False 30

    run kubectl get gateway test-gw-params \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].status}'
    [ "$status" -eq 0 ]
    [ "$output" = "False" ]

    run kubectl get gateway test-gw-params \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].reason}'
    [ "$output" = "InvalidParameters" ]

    run kubectl get gateway test-gw-params \
        -o 'jsonpath={.status.conditions[?(@.type=="Programmed")].status}'
    [ "$output" = "False" ]

    # Envoy must not be programmed: no address should be assigned.
    run kubectl get gateway test-gw-params -o 'jsonpath={.status.addresses}'
    [ -z "$output" ]

    # No Envoy container was started
    run docker ps \
      --filter label=io.x-k8s.cloud-provider-kind.gateway.name=ccm-kind/default/test-gw-params \
      --format='{{.ID}}'
    [ -z "$output" ]

    kubectl delete gateway test-gw-params --ignore-not-found
}

@test "Gateway with unsupported protocol in neither Accepted nor Programmed" {
    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-tcp-only
spec:
  gatewayClassName: cloud-provider-kind
  listeners:
  - name: tcp
    port: 9000
    protocol: TCP
EOF

    wait_for_gateway_condition test-gw-tcp-only Accepted False 30

    run kubectl get gateway test-gw-tcp-only \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].status}'
    [ "$output" = "False" ]

    run kubectl get gateway test-gw-tcp-only \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].reason}'
    [ "$output" = "ListenersNotValid" ]

    run kubectl get gateway test-gw-tcp-only \
        -o 'jsonpath={.status.conditions[?(@.type=="Programmed")].status}'
    [ "$output" = "False" ]

    run kubectl get gateway test-gw-tcp-only \
        -o 'jsonpath={.status.listeners[0].conditions[?(@.type=="Accepted")].status}'
    [ "$output" = "False" ]

    run kubectl get gateway test-gw-tcp-only \
        -o 'jsonpath={.status.listeners[0].conditions[?(@.type=="Accepted")].reason}'
    [ "$output" = "UnsupportedProtocol" ]

    # Envoy must not be programmed: no address should be assigned.
    run kubectl get gateway test-gw-tcp-only -o 'jsonpath={.status.addresses}'
    [ -z "$output" ]

    # No Envoy container was started
    run docker ps \
      --filter label=io.x-k8s.cloud-provider-kind.gateway.name=ccm-kind/default/test-gw-tcp-only \
      --format='{{.ID}}'
    [ -z "$output" ]

    kubectl delete gateway test-gw-tcp-only --ignore-not-found
}

@test "Gateway is Accepted with reason ListenersNotValid when some listeners are unsupported" {
    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-mixed
spec:
  gatewayClassName: cloud-provider-kind
  listeners:
  - name: http
    port: 80
    protocol: HTTP
  - name: tcp
    port: 9000
    protocol: TCP
EOF

    wait_for_gateway_condition test-gw-mixed Accepted True 60

    run kubectl get gateway test-gw-mixed \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].status}'
    [ "$output" = "True" ]

    run kubectl get gateway test-gw-mixed \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].reason}'
    [ "$output" = "ListenersNotValid" ]

    kubectl delete gateway test-gw-mixed --ignore-not-found
}

@test "Gateway is Accepted and Programmed for a valid HTTP gateway" {
    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-accepted
spec:
  gatewayClassName: cloud-provider-kind
  listeners:
  - name: http
    port: 80
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
EOF

    wait_for_gateway_condition test-gw-accepted Accepted True 60
    wait_for_gateway_condition test-gw-accepted Programmed True 120

    run kubectl get gateway test-gw-accepted \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].status}'
    [ "$output" = "True" ]

    run kubectl get gateway test-gw-accepted \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].reason}'
    [ "$output" = "Accepted" ]

    run kubectl get gateway test-gw-accepted \
        -o 'jsonpath={.status.conditions[?(@.type=="Programmed")].status}'
    [ "$output" = "True" ]

    # Envoy container was started
    run docker ps \
      --filter label=io.x-k8s.cloud-provider-kind.gateway.name=ccm-kind/default/test-gw-accepted \
      --format='{{.ID}}'
    [ -n "$output" ]

    # Envoy is programmed ↔ the gateway has been assigned an external IP.
    for i in {1..30}; do
        IP=$(kubectl get gateway test-gw-accepted \
            -o jsonpath='{.status.addresses[0].value}' 2>/dev/null)
        [[ -n "$IP" ]] && break || sleep 2
    done
    echo "Gateway IP: $IP"
    [[ -n "$IP" ]]

    kubectl delete gateway test-gw-accepted --ignore-not-found
}


@test "Gateway is set to Programmed=False when an HTTPRoute uses an invalid regex (Envoy NACK observed)" {
    kubectl delete gateway test-gw-bad-regex --ignore-not-found
    kubectl delete httproute test-route-bad-regex --ignore-not-found

    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-bad-regex
spec:
  gatewayClassName: cloud-provider-kind
  listeners:
  - name: http
    port: 80
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: test-route-bad-regex
spec:
  parentRefs:
  - name: test-gw-bad-regex
  rules:
  - matches:
    - path:
        type: RegularExpression
        value: "[invalid"
    backendRefs:
    - name: some-svc
      port: 80
EOF

    wait_for_gateway_condition test-gw-bad-regex Programmed False 60

    run kubectl get gateway test-gw-bad-regex \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].status}'
    [ "$output" = "True" ]

    run kubectl get gateway test-gw-bad-regex \
        -o 'jsonpath={.status.conditions[?(@.type=="Programmed")].status}'
    echo "$output"
    [ "$output" = "False" ]

    kubectl delete httproute test-route-bad-regex --ignore-not-found
    kubectl delete gateway test-gw-bad-regex --ignore-not-found
}

apply_rapid_route() {
    local match_type="$1" match_value="$2"
    kubectl apply -f - <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: test-route-rapid
spec:
  parentRefs:
  - name: test-gw-rapid
  rules:
  - matches:
    - path:
        type: $match_type
        value: "$match_value"
    backendRefs:
    - name: some-svc
      port: 80
EOF
}

@test "Gateway Programmed condition converges on the last of rapid successive updates" {
    kubectl delete gateway test-gw-rapid --ignore-not-found
    kubectl delete httproute test-route-rapid --ignore-not-found

    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-rapid
spec:
  gatewayClassName: cloud-provider-kind
  listeners:
  - name: http
    port: 80
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
EOF

    for i in 1 2 3; do
        apply_rapid_route RegularExpression "[invalid-$i"
        apply_rapid_route PathPrefix "/valid-$i"
    done
    apply_rapid_route PathPrefix "/final-valid"

    wait_for_gateway_condition test-gw-rapid Programmed True 120

    sleep 3
    run kubectl get gateway test-gw-rapid \
        -o 'jsonpath={.status.conditions[?(@.type=="Programmed")].status}'
    [ "$output" = "True" ]

    for i in 1 2 3; do
        apply_rapid_route PathPrefix "/valid-again-$i"
        apply_rapid_route RegularExpression "[invalid-again-$i"
    done
    apply_rapid_route RegularExpression "[final-invalid"

    wait_for_gateway_condition test-gw-rapid Programmed False 60

    sleep 3
    run kubectl get gateway test-gw-rapid \
        -o 'jsonpath={.status.conditions[?(@.type=="Programmed")].status}'
    [ "$output" = "False" ]

    run kubectl get gateway test-gw-rapid \
        -o 'jsonpath={.status.conditions[?(@.type=="Programmed")].message}'
    echo "$output"
    [[ "$output" == *"Envoy rejected the configuration"* ]]

    apply_rapid_route PathPrefix "/recovered"
    wait_for_gateway_condition test-gw-rapid Programmed True 60

    kubectl delete httproute test-route-rapid --ignore-not-found
    kubectl delete gateway test-gw-rapid --ignore-not-found
}

@test "Gateway deleted before Envoy ACKs is re-added with a different config" {
    kubectl delete gateway test-gw-readd --ignore-not-found
    kubectl delete httproute test-route-readd --ignore-not-found

    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-readd
spec:
  gatewayClassName: cloud-provider-kind
  listeners:
  - name: http
    port: 80
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: test-route-readd
spec:
  parentRefs:
  - name: test-gw-readd
  rules:
  - matches:
    - path:
        type: RegularExpression
        value: "[invalid"
    backendRefs:
    - name: some-svc
      port: 80
EOF

    # Envoy NACKed the config: no full ACK has happened and none ever will.
    wait_for_gateway_condition test-gw-readd Programmed False 60

    kubectl delete httproute test-route-readd
    kubectl delete gateway test-gw-readd

    kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test-gw-readd
spec:
  gatewayClassName: cloud-provider-kind
  listeners:
  - name: http
    port: 80
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: test-route-readd
spec:
  parentRefs:
  - name: test-gw-readd
  rules:
  - matches:
    - path:
        type: PathPrefix
        value: "/different"
    backendRefs:
    - name: some-svc
      port: 80
EOF

    # Neither the NACK recorded for the old Gateway nor its (never completed)
    # ACK tracking may leak into the new one.
    wait_for_gateway_condition test-gw-readd Programmed True 120

    run kubectl get gateway test-gw-readd \
        -o 'jsonpath={.status.conditions[?(@.type=="Accepted")].status}'
    [ "$output" = "True" ]

    kubectl delete httproute test-route-readd --ignore-not-found
    kubectl delete gateway test-gw-readd --ignore-not-found
}

@test "Gateway routes HTTP traffic to pod" {
    wait_no_pods app=MyApp
    # Apply the Gateway and HTTPRoute manifests
    kubectl apply -f "$BATS_TEST_DIRNAME"/../examples/gateway_httproute_simple.yaml

    # Wait for the backend application pod to be ready
    kubectl wait --for=condition=ready pods -l app=MyApp --timeout=60s

    # Retry loop to get the Gateway's external IP address
    for i in {1..10}
    do
        # Fetch the IP address assigned by the load balancer to the Gateway
        IP=$(kubectl get gateway prod-web --output jsonpath='{.status.addresses[0].value}' 2>/dev/null)
        # Check if IP is not empty and break the loop if found
        [[ ! -z "$IP" ]] && break || sleep 1
    done
    # Fail the test if IP is still empty after retries
    if [[ -z "$IP" ]]; then
      echo "Failed to get Gateway IP address"
      return 1
    fi
    echo "Gateway IP: $IP"

    # Get the name of the backend pod
    POD=$(kubectl get pod -l app=MyApp -o jsonpath='{.items[0].metadata.name}')
    echo "Backend Pod: $POD"

    # Retry loop to curl the backend service through the Gateway IP
    for i in {1..10}
    do
        # Curl the /hostname endpoint via the Gateway IP, ignore failures temporarily
        HOSTNAME=$(curl -s --connect-timeout 5 http://${IP}:80/hostname || true)
        # Check if HOSTNAME is not empty and break the loop if successful
        [[ ! -z "$HOSTNAME" ]] && break || sleep 1
    done
     # Fail the test if HOSTNAME is still empty after retries
    if [[ -z "$HOSTNAME" ]]; then
      echo "Failed to get hostname via Gateway"
      return 1
    fi
    echo "Hostname via Gateway (TCP): $HOSTNAME"

    # Assert that the hostname returned by the service matches the actual pod name
    [ "$HOSTNAME" = "$POD" ]

    # Cleanup: Delete the applied manifests
    kubectl delete --ignore-not-found -f "$BATS_TEST_DIRNAME"/../examples/gateway_httproute_simple.yaml
    wait_no_pods app=MyApp
}

@test "Gateway with multiple HTTP Listeners on Same Port with enable-lb-port-mapping" {
    wait_no_pods app=MultiListenerApp
    # Reproduces duplicate --publish=80/tcp causing Docker exit status 125.
    kubectl apply -f "$BATS_TEST_DIRNAME"/../examples/gateway_http_multi_listener.yaml

    # Wait for the backend application pod to be ready
    kubectl wait --for=condition=ready pods -l app=MultiListenerApp --timeout=60s

    # Retry loop to get the Gateway's external IP address
    for i in {1..10}
    do
        IP=$(kubectl get gateway multi-listener-gateway --output jsonpath='{.status.addresses[0].value}' 2>/dev/null)
        [[ ! -z "$IP" ]] && break || sleep 1
    done
    if [[ -z "$IP" ]]; then
      echo "Failed to get Gateway IP address"
      return 1
    fi
    echo "Gateway IP: $IP"

    # Verify the gateway container is reachable (if duplicates existed, container creation would have failed)
    for i in {1..10}
    do
        HOSTNAME=$(curl -s --connect-timeout 5 http://${IP}/hostname -H "Host: route.multi-listener.test" || true)
        [[ ! -z "$HOSTNAME" ]] && break || sleep 1
    done
    if [[ -z "$HOSTNAME" ]]; then
      echo "Failed to get hostname via Gateway"
      return 1
    fi
    echo "Hostname via Gateway: $HOSTNAME"

    # Cleanup
    kubectl delete --ignore-not-found -f "$BATS_TEST_DIRNAME"/../examples/gateway_http_multi_listener.yaml
    wait_no_pods app=MultiListenerApp
}

@test "Gateway serves a Listener added after creation with enable-lb-port-mapping" {
    wait_no_pods app=MyApp
    kubectl apply -f "$BATS_TEST_DIRNAME"/../examples/gateway_httproute_simple.yaml
    kubectl wait --for=condition=ready pods -l app=MyApp --timeout=60s
    POD=$(kubectl get pod -l app=MyApp -o jsonpath='{.items[0].metadata.name}')

    IP=""
    for i in {1..30}
    do
        IP=$(kubectl get gateway prod-web --output jsonpath='{.status.addresses[0].value}' 2>/dev/null)
        [[ ! -z "$IP" ]] && break || sleep 1
    done
    echo "Gateway IP: $IP"
    [[ ! -z "$IP" ]]

    HOSTNAME=""
    for i in {1..30}
    do
        HOSTNAME=$(curl -s --max-time 3 http://${IP}/hostname || true)
        [[ ! -z "$HOSTNAME" ]] && break || sleep 1
    done
    echo "Hostname via port 80: $HOSTNAME"
    [ "$HOSTNAME" = "$POD" ]

    # Add a Listener to the existing Gateway, the running container has to forward it too
    kubectl patch gateway prod-web --type=json \
        -p='[{"op": "add", "path": "/spec/listeners/-", "value": {"name": "prod-web-gw-8080", "protocol": "HTTP", "port": 8080, "allowedRoutes": {"namespaces": {"from": "Same"}}}}]'

    # The Gateway IP is reachable directly on Linux, so also check the port published
    # on the host, which is what the tunnels and port mapping depend on.
    HOST_PORT=""
    for i in {1..30}
    do
        CONTAINER=$(docker ps -q --filter "label=io.x-k8s.cloud-provider-kind.gateway.name=${CLUSTER_NAME}/default/prod-web")
        HOST_PORT=$(docker port "$CONTAINER" 8080/tcp 2>/dev/null | head -n 1 | sed 's/.*://' || true)
        [[ ! -z "$HOST_PORT" ]] && break || sleep 1
    done
    echo "Host port for 8080: $HOST_PORT"
    [[ ! -z "$HOST_PORT" ]]

    HOSTNAME=""
    for i in {1..30}
    do
        HOSTNAME=$(curl -s --max-time 3 http://127.0.0.1:${HOST_PORT}/hostname || true)
        [[ ! -z "$HOSTNAME" ]] && break || sleep 1
    done
    echo "Hostname via host port $HOST_PORT: $HOSTNAME"
    [ "$HOSTNAME" = "$POD" ]

    HOSTNAME=""
    for i in {1..30}
    do
        HOSTNAME=$(curl -s --max-time 3 http://${IP}:8080/hostname || true)
        [[ ! -z "$HOSTNAME" ]] && break || sleep 1
    done
    echo "Hostname via port 8080: $HOSTNAME"
    [ "$HOSTNAME" = "$POD" ]

    NEW_IP=$(kubectl get gateway prod-web --output jsonpath='{.status.addresses[0].value}')
    echo "Gateway IP after adding a Listener: $NEW_IP"
    [ "$NEW_IP" = "$IP" ]

    kubectl delete --ignore-not-found -f "$BATS_TEST_DIRNAME"/../examples/gateway_httproute_simple.yaml
    wait_no_pods app=MyApp
}
