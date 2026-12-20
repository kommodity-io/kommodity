# libkapi

`libkapi` builds an embeddable, Kubernetes-API-compatible server: a generic
apiserver + apiextensions (CRD) server + aggregation layer, backed by
pluggable storage, with extension points for mounting your own HTTP handlers.

It is a standalone package — it does not depend on any other `kommodity`
package (no `pkg/config`, no `pkg/logging`) — so it can be used outside this
repository.

> [!WARNING]
> A built server has **no TLS and no authentication by default**: every
> request is treated as anonymous and always allowed. Use the [authentication
> options](#authentication) to configure authentication and authorization.
> Anyone who can reach the configured listener address without auth options
> has full read/write access to every resource the server exposes. Put a
> TLS-terminating, authenticating proxy in front of it before exposing it
> outside a trusted network.

## Limitations

`libkapi` is meant to eventually become the core that Kommodity itself runs
on, but it isn't ready to take on that role yet. Known fundamentals to
improve before Kommodity could adopt it:

- No TLS support — needs pluggable TLS before it can sit anywhere other than
  behind a fully trusted network. Authentication is now supported via
  [options](#authentication).
- Only each standard API group's GA version is wired (a few beta/alpha-only
  resources like `IPAddress`, `VolumeAttributesClass` aren't exposed yet) —
  see the [Supported API groups](#supported-api-groups) section.
- Relies on extending `k8s.io/kubernetes`'s `legacyscheme.Scheme` global
  singleton to reuse upstream registry storage providers, which constrains
  how a caller can customize the scheme for the groups it wires.
- Admission webhooks must be addressed by `clientConfig.url`: no Services are
  served, so a `clientConfig.service` reference can never resolve.
  `ValidatingAdmissionPolicy` isn't supported — see
  [Admission webhooks](#admission-webhooks).

## Installation

```sh
go get github.com/kommodity-io/kommodity/pkg/libkapi
```

## Usage

### Minimal server

```go
package main

import (
	"context"
	"log"
	"log/slog"

	"github.com/kommodity-io/kommodity/pkg/libkapi"
)

func main() {
	ctx := context.Background()

	server, err := libkapi.New(ctx,
		libkapi.WithAddr(":8080"), // defaults to ":"+$PORT, then ":8080"
		libkapi.WithStorage("postgres://user:pass@localhost/kapi"), // see "Storage" below for other schemes
		libkapi.WithLogger(slog.Default()),
	)
	if err != nil {
		log.Fatal(err)
	}

	if err := server.ListenAndServe(ctx); err != nil {
		log.Fatal(err)
	}
}
```

Once running, the server speaks the real Kubernetes API — point `kubectl` or
`client-go` at it:

```sh
kubectl --server=http://127.0.0.1:8080 get namespaces
kubectl --server=http://127.0.0.1:8080 apply -f my-deployment.yaml
```

### Extending the built server

`WithServerFactory` lets you extend the built server alongside the API
server, on the same address and port. Each registered factory is called
with a `*libkapi.Ctx` exposing whatever it needs:

- `c.HTTPMux()` — mount routes on the server's shared `*http.ServeMux`.
- `c.GRPCServer()` — register services on the server's `*grpc.Server`,
  building it (and registering reflection) the first time it's called.
  Requests are then routed by Content-Type: anything starting with
  `application/grpc` goes to the gRPC server, everything else goes to the
  HTTP mux.
- `c.LoopbackConfig()` — the server's own privileged
  (system:masters-equivalent) identity, for building a client (typed,
  dynamic, or controller-runtime) that a registered service can use once
  the server is actually serving requests.

Pass `WithServerFactory` more than once to register several factories
against the same `Ctx`; they run in the order given.

```go
server, err := libkapi.New(ctx,
	libkapi.WithStorage("sqlite://local.db"),
	libkapi.WithServerFactory(func(c *libkapi.Ctx) error {
		c.HTTPMux().HandleFunc("GET /healthz/custom", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		kubeClient, err := kubernetes.NewForConfig(c.LoopbackConfig())
		if err != nil {
			return err
		}

		myservicepb.RegisterMyServiceServer(c.GRPCServer(), &myServiceImpl{kubeClient: kubeClient})

		return nil
	}),
)
```

Every unmatched HTTP request still falls through to the Kubernetes API
server's own handler. If some factory calls `c.GRPCServer()`, the listener
switches to serve h2c (HTTP/2 over plaintext), since gRPC requires HTTP/2
and `WithTLS` is not yet implemented; a server where no factory ever calls
`c.GRPCServer()` is unaffected and stays on plain HTTP/1.1.

`WithHTTPHandlerFactory` and `WithGRPCServerFactory` still work, as thin,
deprecated wrappers around `WithServerFactory` — prefer `WithServerFactory`
for new code, since it also gives a factory access to whichever of `Ctx`'s
other resources it needs.

### Graceful shutdown

```go
ctx, cancel := context.WithCancel(context.Background())

server, err := libkapi.New(ctx, libkapi.WithStorage("sqlite://local.db"))
if err != nil {
	log.Fatal(err)
}

go func() {
	if err := server.ListenAndServe(ctx); err != nil {
		log.Println(err)
	}
}()

// ... later, on SIGTERM etc.
shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
defer shutdownCancel()

if err := server.Shutdown(shutdownCtx); err != nil {
	log.Println(err)
}
```

### Storage

`WithStorage` takes a polymorphic connection string, dispatched by URL scheme:

| Scheme                                                             | Behavior                                                                                                                                                                                                                |
| ------------------------------------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `postgres://`, `postgresql://`, `mysql://`, `sqlite://`, `nats://` | Spawns an in-process [Kine](https://github.com/k3s-io/kine) endpoint (via `k3s-io/kine/pkg/endpoint.Listen`, as a goroutine — no subprocess) that translates the etcd3 client protocol into the given SQL/NATS dialect. |
| `etcd://host:port`                                                 | Talks directly to an already-running etcd3-compatible endpoint. Nothing is spawned.                                                                                                                                     |
| `unix:///path/to/socket`                                           | Talks directly to an already-running etcd3-compatible endpoint over a Unix socket (for example, a Kine instance you started yourself). Nothing is spawned.                                                              |

`Server.Shutdown` waits for any endpoint it spawned to actually finish before
returning.

### Logging

`WithLogger` is the single logging entry point: pass a `*slog.Logger` and all
log output — libkapi's own messages, klog output from the embedded
Kubernetes packages (apiserver, apiextensions-apiserver, kube-aggregator,
client-go), and `sigs.k8s.io/controller-runtime`'s own log output — is
routed through it. `New` bridges all of these to the slog logger
automatically via `logging.InstallKlogAdapter` and
`logging.InstallControllerRuntimeLogAdapter`, so the consumer never needs to
configure either separately.

```go
libkapi.WithLogger(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
    Level: slog.LevelInfo,
})))
```

The klog bridge is process-global (klog has a single backing logger), so the
last `New` call wins; callers that need a different klog configuration can
call `logging.InstallKlogAdapter(logger)` themselves (from
`github.com/kommodity-io/kommodity/pkg/libkapi/logging`), before or after
`New`.

The controller-runtime bridge is also process-global, but — unlike klog —
`sigs.k8s.io/controller-runtime/pkg/log.SetLogger` only takes effect on its
*first* call for the life of the process; later calls (including a second
`New`) are silently ignored by upstream. Without this bridge, any
`sigs.k8s.io/controller-runtime` usage in the process — not just libkapi's
own `WithController` manager, but also a consumer calling
`sigs.k8s.io/controller-runtime/pkg/client.New` directly — prints a one-time
`log.SetLogger(...) was never called; logs will not be displayed` warning
and discards its log output.

### Authentication

`New` accepts variadic `Option` values — the same `Option` type used for
addr/storage/logger/handlers/scheme — that configure authentication and
authorization. If no auth options are passed, the server defaults to
anonymous authentication and always-allow authorization.

```go
server, err := libkapi.New(ctx,
    libkapi.WithStorage("sqlite://local.db"),
    libkapi.WithOIDC(libkapi.OIDCConfig{
        IssuerURL:   "https://accounts.google.com",
        ClientID:    "my-client",
    }),
    libkapi.WithServiceAccount(libkapi.ServiceAccountConfig{
        // SigningKey nil = generate a 4096-bit RSA key in-memory
        KeyPersistence: &libkapi.KeyPersistenceConfig{
            Namespace:  "kommodity-system",
            SecretName: "service-account-signing-key",
        },
    }),
    libkapi.WithAdminAuthorizer(libkapi.AdminAuthorizerConfig{
        // Comma-delimited; a user in any listed group is allowed.
        AdminGroups: "my-admin-group,my-other-admin-group",
    }),
)
```

#### Available options

`New`'s `Option` type is shared by every option below, general and
auth-specific alike — pass any combination, in any order.

| Option                                           | Description                                                                                                                                                                                            |
| ------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `WithAddr(addr string)`                          | Sets the listener address, e.g. `":8080"`. Defaults to `":"+$PORT`, falling back to `":8080"` if `PORT` is unset or invalid.                                                                           |
| `WithStorage(storage string)`                    | Sets the storage connection string. See [Storage](#storage).                                                                                                                                           |
| `WithLogger(logger *slog.Logger)`                | Sets the logger for libkapi's own output and the bridged klog/gRPC/logrus output. See [Logging](#logging). Defaults to `slog.Default()`.                                                               |
| `WithServerFactory(f ServerFactory)`             | Extends the built server via `Ctx` (HTTP mux, gRPC server, loopback client config). See [Extending the built server](#extending-the-built-server). Repeatable.                                        |
| `WithHTTPHandlerFactory(f HTTPHandlerFactory)`   | Deprecated: use `WithServerFactory` instead. Mounts an extra set of routes. See [Extending the built server](#extending-the-built-server). Repeatable.                                                |
| `WithGRPCServerFactory(f GRPCServerFactory)`     | Deprecated: use `WithServerFactory` instead. Registers gRPC services, multiplexed onto the same address and port. See [Extending the built server](#extending-the-built-server). Repeatable.          |
| `WithScheme(scheme *runtime.Scheme)`             | Registers additional types beyond the standard API groups libkapi wires by default.                                                                                                                    |
| `WithTLS(cfg TLSConfig)`                         | Reserved for future use; passing it makes `New` return `ErrNotImplemented`.                                                                                                                            |
| `WithOIDC(cfg OIDCConfig)`                       | Adds an OIDC bearer-token authenticator. Fetches the issuer's discovery document at `IssuerURL/.well-known/openid-configuration` during `New`.                                                         |
| `WithAuthenticator(a Authenticator)`             | Adds a custom `k8s.io/apiserver` request authenticator, tried after OIDC and ServiceAccount and before the anonymous fallback. See [Custom authenticators](#custom-authenticators). Repeatable. |
| `WithServiceAccount(cfg ServiceAccountConfig)`   | Adds a ServiceAccount token authenticator and starts the SA token controller (issues tokens for ServiceAccounts). Optionally persists the signing key to a Secret and watches for key rotation.        |
| `WithAdminAuthorizer(cfg AdminAuthorizerConfig)` | Sets an authorizer that allows health endpoints (anonymous), `system:masters`, any group listed in the configured comma-delimited `AdminGroups`, and `system:serviceaccounts`; denies everything else. |
| `WithRBACAuthorizer(cfg RBACAuthorizerConfig)`   | Sets an authorizer that evaluates real `Role`/`RoleBinding`/`ClusterRole`/`ClusterRoleBinding` objects via upstream Kubernetes's own RBAC authorizer, falling back to `WithAdminAuthorizer`'s exact behavior whenever no RBAC rule matches. See [RBAC authorizer](#rbac-authorizer). |
| `WithAuthorizer(a Authorizer)`                   | Sets a custom authorizer. Use this to plug in any `k8s.io/apiserver` authorizer.                                                                                                                       |
| `WithController(c Controller)`                   | Registers a `Controller` against the server's own privileged loopback identity. See [Controllers](#controllers). Repeatable.                                                                          |
| `WithLeaderElection(cfg LeaderElectionConfig)`   | Enables manager-wide leader election via a `coordination.k8s.io` `Lease`. See [Controllers](#controllers).                                                                                             |
| `WithWebhookServer(cfg WebhookConfig)`           | Enables the manager's webhook server, on its own port. See [Controllers](#controllers).                                                                                                                |
| `WithAdmissionPlugins(plugins ...string)`        | Enables extra upstream admission plugins on top of the always-on webhook plugins. Only `AdmissionPluginNamespaceLifecycle` is supported. See [Admission webhooks](#admission-webhooks). Repeatable.   |
| `WithAudit(cfg AuditConfig)`                     | Writes an `audit.k8s.io/v1` `Event` per request, as selected by an audit policy, to an `io.Writer`. See [Audit logging](#audit-logging).                                                               |
| `WithPostStartHook(fn PostStartHookFunc)`        | Registers a function to run once the listener is bound, before the controller manager starts. See [Post-start and pre-shutdown hooks](#post-start-and-pre-shutdown-hooks). Repeatable.                |
| `WithPreShutdownHook(fn PreShutdownHookFunc)`    | Registers a function to run once during `Shutdown`, before the listener closes. See [Post-start and pre-shutdown hooks](#post-start-and-pre-shutdown-hooks). Repeatable.                               |

#### OIDC

`OIDCConfig` fields:

| Field           | Default     | Description                           |
| --------------- | ----------- | ------------------------------------- |
| `IssuerURL`     | (required)  | OIDC issuer URL.                      |
| `ClientID`      | (required)  | OAuth 2.0 client ID (token audience). |
| `UsernameClaim` | `"email"`   | JWT claim used as the username.       |
| `GroupsClaim`   | `"groups"`  | JWT claim used for group membership.  |
| `ExtraScopes`   | none        | Additional OAuth 2.0 scopes.          |
| `SigningAlgs`   | `["RS256"]` | Accepted JWT signing algorithms.      |

#### Custom authenticators

`WithAuthenticator` plugs any `authenticator.Request` into the chain, after
the built-in OIDC and ServiceAccount authenticators and before the anonymous
fallback. libkapi calls it as-is on every request, so an authenticator whose
configuration changes at runtime (for example, issuers loaded from custom
resources) can swap its own internal state behind a lock without rebuilding
the server:

```go
// reloadable implements authenticator.Request and swaps its issuers
// behind a lock whenever its own controller sees a configuration change.
reloadable := newReloadableAuthenticator()

server, err := libkapi.New(ctx,
    libkapi.WithAuthenticator(reloadable),
    libkapi.WithRBACAuthorizer(libkapi.RBACAuthorizerConfig{AdminGroups: "admins"}),
)
```

#### ServiceAccount

`ServiceAccountConfig` fields:

| Field            | Default                       | Description                                                                                    |
| ---------------- | ----------------------------- | ---------------------------------------------------------------------------------------------- |
| `Issuer`         | `"kubernetes/serviceaccount"` | Issuer for SA tokens.                                                                          |
| `SigningKey`     | (generated)                   | RSA private key for token signing/verification. If nil, a 4096-bit key is generated in-memory. |
| `KeyPersistence` | nil                           | If set, the signing key is persisted to a Secret (see below).                                  |
| `RootCA`         | nil                           | CA certificate included in token secrets as `ca.crt`.                                          |
| `TokenGetter`    | (loopback)                    | Validates SA existence. If nil, built from the server's loopback client.                       |
| `SecretsGetter`  | (loopback)                    | Validates Secret existence. If nil, built from the server's loopback client.                   |

`KeyPersistenceConfig` fields:

| Field                   | Default         | Description                                                                                                                          |
| ----------------------- | --------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| `Namespace`             | (required)      | Namespace for the signing key Secret. Created if it doesn't exist.                                                                   |
| `SecretName`            | (required)      | Name of the signing key Secret.                                                                                                      |
| `TokenSecretsNamespace` | `"kube-system"` | Namespace where SA token secrets are listed for rotation.                                                                            |
| `OnTokenRotated`        | nil             | Callback called for each SA token secret rotated during key rotation. Use this for side effects like updating autoscaler ConfigMaps. |

#### RBAC authorizer

`WithRBACAuthorizer` is `WithAdminAuthorizer` plus real RBAC rule
evaluation: it tries upstream Kubernetes's own RBAC authorizer first —
reading `Role`, `RoleBinding`, `ClusterRole`, and `ClusterRoleBinding`
objects through informer-backed listers, so `kubectl auth can-i` reflects
whatever those objects actually say — and falls back to exactly
`WithAdminAuthorizer`'s behavior (`system:masters`, `AdminGroups`,
`system:serviceaccounts`, health endpoints) whenever no RBAC rule matches.
This ordering is safe because upstream's RBAC authorizer only ever returns
Allow or NoOpinion for a request, never a terminal Deny — RBAC is purely
additive.

```go
server, err := libkapi.New(ctx,
    libkapi.WithStorage("sqlite://local.db"),
    libkapi.WithOIDC(libkapi.OIDCConfig{IssuerURL: "https://accounts.google.com", ClientID: "my-client"}),
    libkapi.WithRBACAuthorizer(libkapi.RBACAuthorizerConfig{
        // Deny-by-default fallback, same format as AdminAuthorizerConfig.AdminGroups.
        AdminGroups: "my-admin-group,my-other-admin-group",
    }),
)
```

`RBACAuthorizerConfig` fields:

| Field         | Default    | Description                                                                                                                  |
| ------------- | ---------- | ------------------------------------------------------------------------------------------------------------------------------ |
| `AdminGroups` | (required) | Comma-delimited fallback admin groups — same format as `AdminAuthorizerConfig.AdminGroups`. At least one group is required. |

The RBAC authorizer's listers read from a `SharedInformerFactory` that only
exists once the server's own `LoopbackClientConfig` is available — a
chicken-and-egg `WithAuthorizer` itself doesn't have to solve, since
`WithRBACAuthorizer` handles it internally: the returned authorizer starts
with no listers installed, and `New` finishes wiring them up synchronously,
entirely before `ListenAndServe` is ever called, so no real request can
reach the authorizer before it's ready. It deliberately doesn't make a
direct API call per Authorize check (informer listers instead) — a direct
call would need the very authorization decision it's trying to compute,
recursively, since the client it would call through is this same server.

#### Security posture

| Options passed                                                              | Authenticator                            | Authorizer                    |
| ----------------------------------------------------------------------------- | ----------------------------------------- | ------------------------------ |
| None                                                                        | anonymous                                | always-allow                  |
| Auth options, no `WithAuthorizer`/`WithAdminAuthorizer`/`WithRBACAuthorizer` | union of strategies + anonymous fallback | always-allow (logged warning) |
| Auth options + `WithAuthorizer`/`WithAdminAuthorizer`/`WithRBACAuthorizer`   | union of strategies + anonymous fallback | caller's authorizer           |

### Controllers

`WithController` registers reconcilers and/or runnables against a single
[controller-runtime](https://github.com/kubernetes-sigs/controller-runtime)
`Manager` that libkapi builds, owns, and runs for the life of the `Server`,
using the server's own privileged (`system:masters`-equivalent) loopback
identity — the same one libkapi uses internally for its own SA token
controller and signing-key rotation. `SetupWithManager` is called once per
`Controller`, synchronously, during `New` — before the server starts
serving, so it should only *register* work (reconcilers via
`ctrl.NewControllerManagedBy(mgr)`, `Runnable`s via `mgr.Add`, webhook
handlers via `mgr.GetWebhookServer().Register`); making an actual API call
via `mgr.GetClient()` at that point fails, since nothing is listening on the
network yet. Do that from a `Runnable`'s `Start` or a reconciler's
`Reconcile` instead — both only run after `ListenAndServe` binds the
listener.

```go
type Controller interface {
	SetupWithManager(mgr Manager) error
}
```

`Manager` is a re-export of `ctrl.Manager` — implementing `Controller`
doesn't require importing `sigs.k8s.io/controller-runtime` directly.

```go
server, err := libkapi.New(ctx,
	libkapi.WithAddr(cfg.Addr),
	libkapi.WithStorage(cfg.Storage),
	libkapi.WithScheme(scheme), // register MyType's GVK first
	libkapi.WithController(myController),
)
```

A registered `Controller`'s error (from `Reconcile` or a `Runnable.Start`)
is logged, not fatal to the server. On `Shutdown`, the manager is stopped
- and given a real chance to finish its own cleanup - *before* the API
server's listener closes: a `Runnable` that watches `ctx.Done()`, does
cleanup with a fresh `context.Background()`-derived context, and then
returns (e.g. deleting its own registered object) will have that call
actually land instead of racing a closed socket.

#### Leader election

`WithLeaderElection` enables manager-wide leader election backed by a
`coordination.k8s.io/v1` `Lease`, using the server's own privileged loopback
identity. Without it (the default), every registered `Controller` runs
unmodified on every replica — they must be written to tolerate that.

| Field       | Default     | Description                                     |
| ----------- | ----------- | ------------------------------------------------ |
| `ID`        | (required)  | Name of the `Lease` object contenders coordinate on. |
| `Namespace` | `"default"` | The `Lease`'s namespace.                          |

#### Webhooks

`WithWebhookServer` enables the manager's webhook server, bound to
`127.0.0.1` only. Any registered `Controller` can call
`mgr.GetWebhookServer().Register(path, handler)` in its own
`SetupWithManager` — no change to the `Controller` interface. The server
only ever needs to answer admission/conversion calls made by the API server
built into this same process, never a Service or any other host, so there's
no cluster networking to configure — `WebhookConfig{}` is a valid, complete
config on its own.

| Field      | Default       | Description                                                                                                       |
| ---------- | ------------- | ------------------------------------------------------------------------------------------------------------------ |
| `Port`     | `9443`        | Port the webhook server listens on.                                                                                |
| `DNSNames` | `["localhost"]` | Subject Alternative Names embedded in the self-signed certificate `New` generates. The default matches the only hostname a caller dialing `127.0.0.1` from this host would ever use. |

`New` provisions a self-signed serving certificate on startup at the fixed
path `os.TempDir()/k8s-webhook-server/serving-certs` (controller-runtime's
own default `CertDir`) **only if one isn't already there** — restarts reuse
the same certificate instead of invalidating whatever `caBundle` was
registered on a `Validating`/`MutatingWebhookConfiguration`. libkapi does
not rotate this certificate or support supplying your own CA — both are
natural follow-ups, not implemented in this version.

### Admission webhooks

Every server runs the `MutatingAdmissionWebhook` and
`ValidatingAdmissionWebhook` admission plugins, so a
`MutatingWebhookConfiguration` or `ValidatingWebhookConfiguration` created
through the API is actually invoked — for the standard resources, for
custom resources, and for `APIService`s alike. As in kube-apiserver, a new or
changed webhook configuration takes effect once the plugins' informers
observe it, not synchronously with the write that created it.

Address webhooks by `clientConfig.url` (e.g. the `127.0.0.1` address of a
[`WithWebhookServer`](#webhooks) handler, with its certificate as
`caBundle`): libkapi serves no Services, so a `clientConfig.service`
reference fails every call with `ErrServiceResolutionUnsupported`.

`ValidatingAdmissionPolicy` and `ValidatingAdmissionPolicyBinding` are not
served, because their admission plugin isn't run — storing policies that are
never enforced would be worse than rejecting them.

No other admission plugin runs by default. `WithAdmissionPlugins` opts into
more of upstream's; today that's only `AdmissionPluginNamespaceLifecycle`,
which matches kube-apiserver by rejecting writes into a namespace that
doesn't exist (or is terminating) and refusing to delete `default`,
`kube-system`, and `kube-public`. libkapi's own system writes always create
their namespace first, so they're unaffected. Any other plugin name makes
`New` return `ErrUnsupportedAdmissionPlugin`.

```go
server, err := libkapi.New(ctx,
	libkapi.WithStorage("sqlite://local.db"),
	libkapi.WithAdmissionPlugins(libkapi.AdmissionPluginNamespaceLifecycle),
)
```

### Audit logging

`WithAudit` writes one JSON-encoded `audit.k8s.io/v1` `Event` per line to
`AuditConfig.Writer` for every request — to standard resources, custom
resources, and aggregated APIs alike — that `AuditConfig.Policy`, a regular
`audit.k8s.io/v1` `Policy` document, selects.

```go
server, err := libkapi.New(ctx,
	libkapi.WithStorage("sqlite://local.db"),
	libkapi.WithAudit(libkapi.AuditConfig{
		Policy: policyYAML, // e.g. read from a file, or //go:embed'ed
		Writer: os.Stdout,
	}),
)
```

Events are written synchronously on the request path, like
kube-apiserver's default `blocking` audit log mode: a slow `Writer` slows
down every audited request, so buffer it yourself if it isn't fast. The
`Writer` is called concurrently and must be safe for that. An invalid or
empty policy makes `New` return `ErrInvalidAuditPolicy`; a nil `Writer`,
`ErrAuditWriterRequired`.

### Post-start and pre-shutdown hooks

`WithPostStartHook` and `WithPreShutdownHook` are a lighter-weight
alternative to [`WithController`](#controllers) for simple background work
(e.g. a heartbeat loop) that needs the server's privileged loopback identity
but not a full `Controller`/`Manager` — no scheme registration, no
reconciler/`Runnable` boilerplate, just a function.

```go
type PostStartHookFunc func(ctx context.Context, loopbackConfig *rest.Config) error
type PreShutdownHookFunc func(ctx context.Context, loopbackConfig *rest.Config) error
```

- `WithPostStartHook` registrations run once, synchronously, in registration
  order, after `ListenAndServe`'s listener is bound and before the
  controller manager (if any) starts. A hook's error fails `ListenAndServe`
  with an ordinary Go error — unlike a failing `k8s.io/apiserver`-native
  post-start hook, which calls `klog.Fatal` and kills the process.
  `/readyz` reports not ready (via its `libkapi-post-start-hooks` check)
  until every hook has returned, so readiness probes don't route traffic to
  a server whose hooks are still, e.g., installing CRDs. `/healthz` and
  `/livez` don't wait for hooks.
- `WithPreShutdownHook` registrations run once, synchronously, in
  registration order, during `Shutdown` — after the controller manager (if
  any) has stopped, but before the listener closes, so a hook still has a
  real chance to make one last privileged API call. Bounded by `Shutdown`'s
  own `ctx`, the same way the controller manager's stop is: a hook that
  ignores `ctx` only delays `Shutdown`, it never hangs it forever. A hook's
  error is logged, not fatal.

Both are passed the same privileged (`system:masters`-equivalent)
`loopbackConfig` `Controller`/`Manager` use internally, so a hook can build
whatever client it needs (`kubernetes.NewForConfig`, `client.New`, etc.).

### Supported API groups

The following standard Kubernetes API groups are wired using upstream
`k8s.io/kubernetes` registry storage providers — not hand-written REST
storage — at each group's GA version:

- `(core) v1` — `Namespace`, `Secret`, `ConfigMap`, `ServiceAccount`, `Event`, `ResourceQuota`(no`Pod`, `Service`, `Node`, `PersistentVolume(Claim)`, `ReplicationController`, or `PodTemplate` — those come from a much heavier upstream provider that also wires kubelet clients and Service IP/port allocators, out of scope for this library)
- `apps/v1` — `Deployment`, `StatefulSet`, `DaemonSet`, `ReplicaSet`, `ControllerRevision`
- `batch/v1` — `Job`, `CronJob`
- `rbac.authorization.k8s.io/v1` — `Role`, `RoleBinding`, `ClusterRole`, `ClusterRoleBinding`
- `authorization.k8s.io/v1` — `SubjectAccessReview`, `SelfSubjectAccessReview`, `LocalSubjectAccessReview`, `SelfSubjectRulesReview`, all answered by the server's own configured authorizer (so `kubectl auth can-i` works). `SelfSubjectRulesReview` reports `incomplete: true` when that authorizer can't enumerate its own rules (e.g. `WithAdminAuthorizer`, `WithRBACAuthorizer`)
- `admissionregistration.k8s.io/v1` — `MutatingWebhookConfiguration`, `ValidatingWebhookConfiguration`, enforced by the server's own admission chain (see [Admission webhooks](#admission-webhooks)); not `ValidatingAdmissionPolicy`/`ValidatingAdmissionPolicyBinding`
- `networking.k8s.io/v1` — `NetworkPolicy`, `Ingress`, `IngressClass`
- `storage.k8s.io/v1` — `StorageClass`, `VolumeAttachment`, `CSINode`, `CSIDriver`, `CSIStorageCapacity`
- `coordination.k8s.io/v1` — `Lease` (used by `WithLeaderElection`; see [Controllers](#controllers))

Plus full `CustomResourceDefinition` support via `apiextensions-apiserver`
and API aggregation via `kube-aggregator`.

Only each group's GA version is wired; a few beta/alpha-only resources
(for example `networking.k8s.io/v1beta1`'s `IPAddress`, `storage.k8s.io`'s
`VolumeAttributesClass`) are not exposed. Groups beyond the nine listed
above (`discovery.k8s.io`, `policy`, and so on) are not wired at all — a
caller needing more would need to extend `libkapi` itself.

## Reference

### `func New(ctx context.Context, opts ...Option) (*Server, error)`

Builds a full generic apiserver + apiextensions (CRD) server + aggregation
layer, wired to the standard Kubernetes API groups and backed by the storage
configured via `WithStorage`, plus any caller-supplied HTTP handlers. The
server is **not** started until `ListenAndServe` is called.

`opts` configure everything — see [Available options](#available-options).
If no auth options are passed, the server defaults to anonymous
authentication and always-allow authorization.

### `func logging.InstallKlogAdapter(logger *slog.Logger)`

Bridges klog output to the consumer's slog logger so that the embedded
Kubernetes packages route their log output through `logger` instead of
klog's default stderr writer. Called automatically by `New`; also safe to
call independently. If `logger` is nil, `slog.Default()` is used. The
bridge is process-global (klog has a single backing logger).

### `func logging.InstallControllerRuntimeLogAdapter(logger *slog.Logger)`

Bridges `sigs.k8s.io/controller-runtime`'s global logr sink to the
consumer's slog logger, so any controller-runtime usage in the process —
`WithController`'s manager, or a consumer calling
`sigs.k8s.io/controller-runtime/pkg/client.New` directly — logs through
`logger` instead of printing a one-time `log.SetLogger(...) was never
called` warning and discarding its output. Called automatically by `New`.
If `logger` is nil, `slog.Default()` is used. The bridge is process-global
and takes effect only on its first call for the life of the process — see
[Logging](#logging).

### `type TLSConfig struct`

Reserved for future external TLS support. Not implemented in this version;
exists so the public API won't need a breaking change once TLS support is
added.

| Field      | Type     |
| ---------- | -------- |
| `CertFile` | `string` |
| `KeyFile`  | `string` |

### `type Ctx struct`

Exposes the resources available to a `ServerFactory`. New accessors can be
added here over time without changing `ServerFactory`'s signature.

| Method                                     | Description                                                                                                                                     |
| ------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ |
| `HTTPMux() *http.ServeMux`                  | The server's shared mux, for mounting additional routes.                                                                                         |
| `LoopbackConfig() *restclient.Config`       | The server's own privileged (system:masters-equivalent) identity, for building whatever client a factory needs.                                  |
| `GRPCServer() *grpc.Server`                 | The server's gRPC server, built (with reflection registered) the first time it's called. See [Extending the built server](#extending-the-built-server). |

### `type ServerFactory func(*Ctx) error`

libkapi's extension-point type. Each factory passed via `WithServerFactory`
is called with a shared `*Ctx` during `New`; use whichever of its resources
you need. Replaces the narrower `HTTPHandlerFactory` and `GRPCServerFactory`.

### `type HTTPHandlerFactory func(*http.ServeMux) error`

Deprecated: use `ServerFactory` via `WithServerFactory` instead. Each factory
passed via `WithHTTPHandlerFactory` is called with the server's shared
`*http.ServeMux` during `New`; register whatever routes you need on it. Any
request that doesn't match a registered route falls through to the built API
server's own handler.

### `type GRPCServerFactory func(*grpc.Server) error`

Deprecated: use `ServerFactory` via `WithServerFactory` instead. Each factory
passed via `WithGRPCServerFactory` is called with the server's shared
`*grpc.Server` during `New`; register whatever gRPC services you need on it.

### `type Server struct`

A built, not-yet-started libkapi server. Construct one with `New`.

#### `func (s *Server) ListenAndServe(ctx context.Context) error`

Binds the listener and blocks until `ctx` is canceled, `Shutdown` is called,
or an unrecoverable error occurs. Returns `ErrServerAlreadyStarted` if called
more than once.

#### `func (s *Server) Shutdown(ctx context.Context) error`

Gracefully stops the HTTP listener, the apiserver's background run loop, and
(if `WithStorage` spawned one) the embedded Kine endpoint, waiting for
each to actually finish. Returns `ErrServerNotStarted` if `ListenAndServe`
was never called.

### Errors

| Sentinel                         | Returned when                                                                                                     |
| -------------------------------- | ----------------------------------------------------------------------------------------------------------------- |
| `ErrUnsupportedConnectionScheme` | `WithStorage`'s scheme has no known storage backend.                                                              |
| `ErrEmptyConnectionString`       | `WithStorage` is empty or never called.                                                                           |
| `ErrEmptyStorageEndpoint`        | An `etcd://` or `unix://` connection string has no host or path.                                                  |
| `ErrGroupVersionNotRegistered`   | A standard API group has no version registered in the scheme (should not happen with the default scheme).         |
| `ErrServerAlreadyStarted`        | `ListenAndServe` is called more than once on the same `*Server`.                                                  |
| `ErrServerNotStarted`            | `Shutdown` is called before `ListenAndServe`.                                                                     |
| `ErrNotImplemented`              | `WithTLS` is used.                                                                                                |
| `ErrOIDCIssuerRequired`          | `WithOIDC` is called with an empty `IssuerURL`.                                                                   |
| `ErrOIDCClientIDRequired`        | `WithOIDC` is called with an empty `ClientID`.                                                                    |
| `ErrAdminGroupRequired`          | `WithAdminAuthorizer` or `WithRBACAuthorizer` is called with an `AdminGroups` that contains no non-empty group after splitting on commas. |
| `ErrLeaderElectionIDRequired`    | `WithLeaderElection` is called with an empty `ID`.                                                                |
| `ErrUnsupportedAdmissionPlugin`  | `WithAdmissionPlugins` is passed a plugin other than the `AdmissionPlugin*` constants.                            |
| `ErrAuditWriterRequired`         | `WithAudit` is called with a nil `Writer`.                                                                        |
| `ErrInvalidAuditPolicy`          | `WithAudit`'s `Policy` isn't a valid, non-empty `audit.k8s.io/v1` `Policy`.                                       |
