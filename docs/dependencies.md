# Dependencies

The third-party modules the repository requires, and what was checked before
each was added. The root module requires none. An entry states facts about the
pinned version. A change to a pin, or a new requirement, adds or updates its
entry in the same change as the manifest edit.

Each entry records: the packages used, the repository health report and policy
test of the module's repository (`rsx analyze`, `rsx policy test`), the
license against this repository's Apache-2.0, the advisories known for the
pinned version and its dependencies, the age of the release at the pin, and the
pin.

## github.com/ergochat/irc-go

Required by `adapter/chat/irc` (`irc.chat`).

| | |
| --- | --- |
| Packages used | `ircmsg` (parsing and building IRC lines and message tags), `ircevent` (the connection: registration, capability negotiation, SASL, callbacks) |
| Repository | `ergochat/irc-go`; maintained by the authors of the Ergo IRC server, which it backs |
| Health report | `rsx analyze` 5.6 of 10: maintenance 9.0, license 10, release hygiene 10; activity and adoption score low, which reflects the repository's stars and commit volume and not neglect |
| Policy | `rsx policy test` passes |
| License | ISC, compatible with Apache-2.0 |
| Advisories | OSV lists none for any version |
| Transitive dependencies | none: its `go.mod` has no `require` |
| Release at the pin | v0.7.0, published 2026-08-09, the latest release; older than the 14-day gate when pinned |
| Pin | `v0.7.0`, exact. The default branch holds unreleased changes to the `ircevent` reconnect loop (2026-08-21 to 2026-08-23); they are not taken, and the adapter does not use that loop |

`adapter/chat/irc/deps_test.go` pins the requirement: the module's one
third-party requirement is this module at this version, with nothing indirect
behind it.
