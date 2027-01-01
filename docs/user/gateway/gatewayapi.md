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
