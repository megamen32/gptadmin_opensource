# BezAuthority v0.6 admission model (U3–U5)

Run in this directory with the [TLC v1.8.0 jar](https://github.com/tlaplus/tlaplus/releases/tag/v1.8.0)
(`b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7`):

```sh
java -XX:+UseParallelGC -Xmx1500m -cp "$TLA_JAR" tlc2.TLC -workers 4 -metadir "$TMPDIR/states" BezAuthority.tla
```

The finite graph has two independent executors, one subject, three signed
policy versions (grant, revoke, regrant are possible), two coordinator keys,
two epochs, two operation IDs and two command hashes. The model assumes one
policy signer, authenticated messages, atomic durable executor transitions and
an immutable subject/sequence for each operation ID. The sequence is the ID's
numeric label here. A hub is only a delivery path: delivery can be repeated
and reordered arbitrarily. Dropped messages, denial, identical policy replay,
receipt reads and restarts preserving durable state are stuttering steps.
Deadlock checking is disabled because a fully retired finite history may end.

`seen` and `violations` are history variables, never admission inputs. Before
repair, independent negative controls produced TLC counterexamples:

| Invariant | Remove or weaken | Witness |
|---|---|---|
| MonotoneRights | change `v > old.version` to `>=` | same version changes grant |
| ExactFence | omit `k = old.key` | another key at the current epoch |
| NoDuplicate | omit `op >= old.floor` | admit, retire, replay the original |

With all guards present TLC explored 75,625 distinct states, depth 17, with
no violations. This is bounded safety evidence for admission, not liveness,
disk rollback protection, cryptographic verification, or conformance of a
deployed binary. Previously admitted work may complete after a switch.
