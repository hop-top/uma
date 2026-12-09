# Adapter sessions: one provider connection shared by receive and effects

Status: accepted.

Today the engine opens a fresh `adapter.Instance` for every use: each send,
reconcile, history read, refetch and each receiver connection
(`runtime.OpenOutbound`, closed by its caller). Factories hold no state. That
suits adapters whose effects travel over a separate transport (REST, SMTP). A
provider whose effects are only possible on the live, registered connection
that also receives, such as IRC, cannot send from an instance that is not that
connection.

## Options

1. **Per-send connection inside the adapter.** No core change. Costs a
   registration, joins and a flood budget per send, and a second client for
   the account while `Run` is connected; echoes of the sends never reach the
   receiving connection.
2. **A session owned by the receive-lease holder.** Rejected. The lease gates
   receiving only; work items are claimed by any worker of any process, so the
   process executing a send is not the lease holder, and a channel with no
   receiver has no owner at all. `ProtocolState` is stored data and cannot
   route a send to another process.
3. **An adapter-held session the engine keeps between uses, per process.**
   Chosen.
4. **`ProtocolState`.** Cannot hold a live connection; stays the home of
   cursors.
5. **A package-level registry inside the adapter.** No core change, but no
   shutdown hook, no reference count owner and a global per process; every
   such adapter would reinvent it.

## Decision

A factory may implement the optional `adapter.SessionFactory`. The engine then
holds one `adapter.Session` per channel and channel revision, per process, and
every use of the channel attaches to it.

- The engine creates the session on the first use (a receiver connection or any
  effect), reference-counts attachments, and closes the session after
  `Config.SessionIdle` without one (default 2 minutes), when the engine
  closes, when its channel revision is replaced, or when the session reports
  itself dead.
- `Session.Attach` returns the adapter's own `Instance`, so the capability
  interfaces keep their type assertions. Closing that instance detaches; it
  does not close the connection.
- The receive lease, the supervisor and reconnect policy are unchanged: `Run`
  still returns retryable errors on disconnect and the supervisor still owns
  backoff. The session redials on demand for either user.
- Credentials are resolved by the adapter per dial, through the attaching
  use's `Dependencies`. Rotating a credential value takes effect at the next
  dial; rotating the channel's `CredentialRef` takes effect at once.
- Sharing is per process. Several processes sharing a store each hold their own
  session, so an adapter using sessions documents what its provider does with
  several connections for one account.
- `Factory.Open` stays required and is the path of a host that composes
  factories outside the engine.

Additive under [compatibility.md](../compatibility.md): a new optional adapter
interface found by type assertion and a `Config` field whose zero value keeps
today's behaviour. `adapter.ContractMajor` stays 3; a factory without
`SessionFactory` behaves exactly as before.
