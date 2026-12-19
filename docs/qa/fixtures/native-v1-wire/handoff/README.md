# Native-v1 Rights-to-claim rehearsal

Linux, unprivileged user, `strace`, Python 3 and the already pinned Go module
cache. From the repository run:

```sh
docs/qa/fixtures/native-v1-wire/handoff/run.sh
```

The runner uses a disposable Go overlay and workspace to exercise the actual
ShellMCP Rights store, shared QA canonical-wire verifier, operation journal,
and literal argv runner. Normal Go package discovery and module maintenance
do not include these fixture sources or dependencies.

The synthetic owner signs the explicit `bza-native-v1:literal_argv`
permission for one executor and the separately pinned subject. A draft grant,
another key/domain, an invalid signature, and revoke-before-claim cannot
reserve an operation. The native grant does not authorize an old draft.
The current full Rights record and exact signed operation are checked under
the same lock as the durable claim. The claim is released before the effect.

The finite verifier and a one-entry test PATH pin the fixture to local
`/usr/bin/printf`. The real runner passes the original literal argv,
records one process start and returns the original durable result on retry
after reopening the executor. Payload-free syscall observation checks for
zero outgoing IP requests. This does not enable a product capability,
authorize arbitrary shell commands, alter owner provisioning, or test
Hub ingress, production PATH resolution or cross-machine failover.

For the joined QA harness, also overlay `consumer_linux.go.in` into the
ShellMCP server package and pass both `gptadmin_v06_rehearsal` and
`gptadmin_v06_native_v1_qa`. Use the real runtime's `NewNativeV1QAConsumer`,
existing locally provisioned signed Rights, and `Consume` with the exact
sealed original plus independently pinned subject, executor, operation and
canonical arguments. The consumer returns a terminal proof only from a
committed executor journal slot. A different Hub receipt ID or serialized
original does not match. This fixture has no production endpoint, custom
execution callback, or native authorization fallback.
