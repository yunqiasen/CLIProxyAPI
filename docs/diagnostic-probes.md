# Pinned plugin model diagnostics

The host model callback accepts an optional `diagnostic_probe` flag for a
non-streaming diagnostic. Both `auth_id` and `forced_provider` are required.
The ordinary external API does not accept this flag from client headers or bodies.

A diagnostic uses the production translation, transport and credential selection
path, but selects the pinned credential without requiring a registered model
shard. This permits the FreeTier management probe to test a model excluded from
the public catalog, even when the vendor has no enabled models. Credential disable
flags, vendor restrictions and cancellation remain in effect.

The host creates trusted executor metadata (`diagnostic_probe`, internal source,
pinned auth). FreeTier validates the target against its full vendor catalog before
allowing the diagnostic to execute a disabled model. Reserved diagnostic headers
grant no privileges and are removed before upstream execution. A diagnostic does
not enable a model or change model aliases. FreeTier's existing request-stop error
contract prevents retrying or cooling credentials after a failed diagnostic.

Regression boundaries:

- `sdk/api/handlers/model_execution_test.go`: unregistered models, exact credential,
  disabled credentials, public header forgery, scoped internal execution.
- `internal/pluginhost/rpc_probe_retry_test.go`: single attempt and no failure cooling.
- FreeTier management and executor integration tests: aliases, all-disabled catalog,
  unknown targets and preserved model settings.
