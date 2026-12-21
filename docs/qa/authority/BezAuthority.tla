------------------------- MODULE BezAuthority -------------------------
EXTENDS Naturals
CONSTANTS Executors, Coordinators
VARIABLES state, violations

\* One subject; two stable operation IDs whose original sequence is 1 or 2.
Ops == 1..2
Hashes == {"original", "conflict"}
Empty == [version |-> 0, grant |-> FALSE, epoch |-> 0, key |-> "none",
          journal |-> [op \in Ops |-> "absent"], floor |-> 1, seen |-> {}]
Init == /\ state = [e \in Executors |-> Empty]
        /\ violations = {}

\* Observers below are not inputs to the admission decisions.
Record(e, next, failures) ==
    /\ state' = [state EXCEPT ![e] = next]
    /\ violations' = violations \cup failures

Policy(e, v, g) ==
    LET old == state[e] IN
    /\ v > old.version
    /\ Record(e, [old EXCEPT !.version = v, !.grant = g],
          IF v < old.version \/ (v = old.version /\ g # old.grant)
          THEN {"rights"} ELSE {})

Switch(e, k) ==
    /\ state[e].epoch < 2
    /\ Record(e, [state[e] EXCEPT !.epoch = @ + 1, !.key = k], {})

Deliver(e, op, hash, n, k) ==
    LET old == state[e] IN
    /\ old.grant
    /\ old.journal[op] = "absent"
    /\ op >= old.floor
    /\ n = old.epoch
    /\ k = old.key
    /\ Record(e, [old EXCEPT !.journal[op] = hash, !.seen = @ \cup {op}],
          (IF <<n,k>> # <<old.epoch,old.key>> THEN {"fence"} ELSE {}) \cup
          (IF op \in old.seen \/ op < old.floor THEN {"duplicate"} ELSE {}))

Retire(e) ==
    LET old == state[e] IN
    /\ old.floor \in Ops
    /\ old.journal[old.floor] # "absent"
    /\ Record(e, [old EXCEPT !.journal[old.floor] = "absent", !.floor = @ + 1], {})

Next == \E e \in Executors :
    \/ \E v \in 1..3, g \in BOOLEAN : Policy(e,v,g)
    \/ \E k \in Coordinators : Switch(e,k)
    \/ \E op \in Ops, h \in Hashes, n \in 1..2, k \in Coordinators : Deliver(e,op,h,n,k)
    \/ Retire(e)

MonotoneRights == "rights" \notin violations
ExactFence == "fence" \notin violations
NoDuplicate == "duplicate" \notin violations
=======================================================================
