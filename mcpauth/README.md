# MCP SQL storage

`SQLStore` persists credentials, approval requests and decisions, one-time token
consumption, command admission and usage. `PostgresStore` is a compatibility alias.
The host chooses a backend explicitly; neither constructor falls back to another.

For PostgreSQL, use the configured `store.PostgreSQLStore.MCPStore()`; its schema
migration installs the credential/admission/usage tables. Call `InitApprovals` to
install approval state alongside them.

For an explicitly selected SQLite host, `store.SQLiteStore.MCPStore()` and
`store.DBStore.MCPStore()` return the ledger and an initialization error. These
create MCP tables in the existing session database; they borrow the host handle
and do not close it separately. `InitApprovals` adds the same approval contract.
Keep the file on persistent storage and run one application replica.

SQLite transactions reserve their writer before reads, serializing issuance
and consumption across handles sharing the file. Token and request secrets are
hashed; raw credentials are delivered only after the consumed receipt and token
hash commit together. Restart/reopen does not allow a second delivery. Exact
TTL, scope grants, owner checks, expiry, revocation and usage semantics match
PostgreSQL. A host requiring four-hour tokens calls `IssueFor` or
`RequestApproval` with its fixed configured duration instead of publishing the
legacy day-based management API as another issuance path.

Back up the entire session file, including `mcp_credentials`, `mcp_approvals`,
`mcp_invocations` and `mcp_usage`. A later combined PostgreSQL migration must
preserve owner IDs, hashes, scopes, expiry/revocation, approval decisions,
consumption receipts and usage together with the host's other durable state.
Changing the configured backend does not migrate data automatically.
