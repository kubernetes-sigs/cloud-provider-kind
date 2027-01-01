## Gateway API support

This provider has support for the [Gateway API](https://gateway-api.sigs.k8s.io/).
It implements the `Gateway` and `HTTPRoute` functionalities and passes the community conformance tests.

The Gateway API controller is enabled by default using the standard channel,
but you can select the Gateway API release channel (standard/experimental) or just disable the feature completely
using the flag `gateway-channel`:

```sh
cloud-provider-kind --gateway-channel standard|experimental|disabled
```

On startup the provider installs the Gateway API CRDs for the selected channel,
together with the `ValidatingAdmissionPolicy` objects that ship with the bundle.
These policies protect against CRD bundle downgrades and, on the experimental
channel, reject `ExternalAuth` filters that list control headers in
`allowedResponseHeaders`. They require Kubernetes 1.30 or newer; on older
clusters they are skipped with a warning and only the CRDs are installed.
Objects that already exist in the cluster are left untouched.

### HTTPS listeners

A listener with `protocol: HTTPS` terminates TLS with the certificates named in
`tls.certificateRefs`, which must be `kubernetes.io/tls` Secrets. A reference
to a Secret in another namespace requires a `ReferenceGrant`. Listeners on the
same port are told apart by SNI, so each needs a distinct `hostname`.

The listener advertises `h2` and `http/1.1` through ALPN, so clients can
negotiate HTTP/2 over TLS.

```yaml
  listeners:
  - name: https
    protocol: HTTPS
    port: 443
    hostname: app.example.test
    tls:
      certificateRefs:
      - name: app-example-test-cert
```

See `examples/gateway_https_listener.yaml` for a complete example.

### Backend protocols (GEP-1911)

The `appProtocol` of the Service port a route points at selects the protocol
spoken to the backend:

- `kubernetes.io/h2c`: HTTP/2 over cleartext, as gRPC servers expect.
- `kubernetes.io/ws`: WebSocket, which every route allows anyway.
- `kubernetes.io/wss`: not supported, since TLS to backends is not implemented.
  The route reports `ResolvedRefs=False` with reason `UnsupportedProtocol`.

Any other value is ignored and the backend is assumed to speak HTTP/1.1.

The protocol is declared on the Service port, not on the route. A gRPC
server, for example, is reached over HTTP/2 like this:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: grpc-app
spec:
  selector:
    app: grpc-app
  ports:
  - name: grpc
    port: 9090
    targetPort: 9090
    appProtocol: kubernetes.io/h2c
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: grpc-app
spec:
  parentRefs:
  - name: my-gateway
  rules:
  - backendRefs:
    - name: grpc-app
      port: 9090
```

Every route pointing at port 9090 of this Service speaks HTTP/2 to the pods,
whatever protocol the client used towards the Gateway.

Clients can speak HTTP/2 to a plain `HTTP` listener with prior knowledge, the
`Upgrade: h2c` handshake of RFC 7540 is not supported.

### HTTP external authorization (GEP-1494)

The experimental channel adds the `ExternalAuth` HTTPRoute filter described in
[GEP-1494](https://gateway-api.sigs.k8s.io/geps/gep-1494/). It delegates
authentication and authorization for a route rule to an external server that
speaks Envoy's `ext_authz` protocol, over either `HTTP` or `GRPC`:

```yaml
    filters:
    - type: ExternalAuth
      externalAuth:
        protocol: HTTP
        backendRef:
          name: authz-svc
          port: 8080
        http:
          path: /auth
          allowedHeaders:
          - X-Request-Id
          allowedResponseHeaders:
          - X-Authenticated-User
```

Requests only reach the backends when the authorization server approves them.
If the server is unreachable, or the `backendRef` cannot be resolved, the rule
fails closed and the route reports `ResolvedRefs=False`.

See `examples/gateway_external_auth.yaml` for a complete example.
