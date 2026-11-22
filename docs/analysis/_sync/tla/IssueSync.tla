---------------------------- MODULE IssueSync ----------------------------
(***************************************************************************)
(* One GitHub issue mirrored into issuepipe's per-repo table.              *)
(*                                                                         *)
(* GitHub side: the issue is edited and may be deleted (a transfer looks   *)
(* the same from the source repository). Each change sends one webhook     *)
(* payload [ver, del]; ver is the issue's updated_at, del marks a          *)
(* "deleted"/"transferred" action. Deliveries arrive in any order          *)
(* (net is a set). A delivery that finds the process down, or fails while  *)
(* it is up (500, timeout, the D1 crash), is lost: GitHub does not retry.  *)
(* A human may redeliver any payload ever sent (GitHub UI "Redeliver").    *)
(*                                                                         *)
(* issuepipe side: the process may crash at any point; Boot runs the       *)
(* cold-start backfill against GitHub's current state before the listener  *)
(* starts (main.go:58-73), so Boot is atomic with respect to deliveries.   *)
(* Each delivery is applied atomically (D1's lock assumed; without it the  *)
(* process crashes, which is the Crash action).                            *)
(*                                                                         *)
(* Fix = FALSE models the code at 06f8a59:                                 *)
(*   webhook: unconditional upsert, action ignored (catalog.go:152)        *)
(*   backfill: upsert listed issues, never delete (backfill.go:73-80)      *)
(* Fix = TRUE models the proposed fixes D2, D3/D4, D6:                     *)
(*   webhook: upsert only if ver >= stored ver; deletes write a tombstone  *)
(*   backfill: guarded upsert, and tombstone rows GitHub no longer lists   *)
(* Periodic = TRUE adds a reconcile that also runs while up (design        *)
(* finding F1); FALSE is boot-only, as today.                              *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS MaxVer,      \* bound on GitHub changes (updated_at values)
          MaxCrashes,  \* bound on process crashes
          Fix,         \* BOOLEAN: proposed fixes on/off
          Periodic,    \* BOOLEAN: reconcile while running
          KnownRepos   \* BOOLEAN: backfill knows the repo without a prior
                       \* successful delivery (design finding F2)

VARIABLES
  gh,          \* [ver: 0..MaxVer, del: BOOLEAN]; ver = 0 means not yet created
  sent,        \* set of payloads GitHub has ever sent
  net,         \* set of payloads in flight
  row,         \* [present, tomb: BOOLEAN, ver: 0..MaxVer]  the SQLite row
  file,        \* repo_<id>.db exists (other issues may already live in it)
  up,          \* process accepting webhooks
  crashes,     \* crashes so far
  lost,        \* a delivery was lost since the last reconcile
  reconciled   \* a reconcile ran and GitHub has not changed since

vars == <<gh, sent, net, row, file, up, crashes, lost, reconciled>>

Payload == [ver: 1..MaxVer, del: BOOLEAN]

Truth   == IF gh.ver > 0 /\ ~gh.del THEN gh.ver ELSE 0   \* 0 = not listed
Visible == IF row.present /\ ~row.tomb THEN row.ver ELSE 0 \* what /v1 exports

TypeOK ==
  /\ gh \in [ver: 0..MaxVer, del: BOOLEAN]
  /\ sent \subseteq Payload /\ net \subseteq sent
  /\ row \in [present: BOOLEAN, tomb: BOOLEAN, ver: 0..MaxVer]
  /\ file \in BOOLEAN
  /\ up \in BOOLEAN /\ crashes \in 0..MaxCrashes
  /\ lost \in BOOLEAN /\ reconciled \in BOOLEAN

Init ==
  /\ gh = [ver |-> 0, del |-> FALSE]
  /\ sent = {} /\ net = {}
  /\ row = [present |-> FALSE, tomb |-> FALSE, ver |-> 0]
  /\ file \in IF KnownRepos THEN {TRUE} ELSE BOOLEAN
  /\ up = TRUE /\ crashes = 0
  /\ lost = FALSE /\ reconciled = FALSE

-------------------------------------------------------------------------
\* GitHub: create or edit (opened/edited/closed/labeled ... all "edit").
Edit ==
  /\ ~gh.del /\ gh.ver < MaxVer
  /\ LET p == [ver |-> gh.ver + 1, del |-> FALSE] IN
       /\ gh' = [gh EXCEPT !.ver = p.ver]
       /\ sent' = sent \cup {p} /\ net' = net \cup {p}
  /\ reconciled' = FALSE
  /\ UNCHANGED <<row, file, up, crashes, lost>>

\* GitHub: delete, or transfer away from this repository.
Delete ==
  /\ gh.ver > 0 /\ ~gh.del /\ gh.ver < MaxVer
  /\ LET p == [ver |-> gh.ver + 1, del |-> TRUE] IN
       /\ gh' = [ver |-> p.ver, del |-> TRUE]
       /\ sent' = sent \cup {p} /\ net' = net \cup {p}
  /\ reconciled' = FALSE
  /\ UNCHANGED <<row, file, up, crashes, lost>>

\* A human presses "Redeliver" on any past delivery.
Redeliver(p) ==
  /\ p \in sent /\ p \notin net
  /\ net' = net \cup {p}
  /\ UNCHANGED <<gh, sent, row, file, up, crashes, lost, reconciled>>

-------------------------------------------------------------------------
\* Webhook handler applies payload p (handler.go:62-80, catalog.go:143).
ApplyRow(p) ==
  IF ~Fix
  THEN [present |-> TRUE, tomb |-> FALSE, ver |-> p.ver]   \* action ignored
  ELSE IF row.present /\ p.ver < row.ver
       THEN row                                             \* stale: no-op
       ELSE [present |-> TRUE, tomb |-> p.del, ver |-> p.ver]

Deliver(p) ==
  /\ p \in net /\ up
  /\ net' = net \ {p}
  /\ row' = ApplyRow(p)
  /\ file' = TRUE
  /\ UNCHANGED <<gh, sent, up, crashes, lost, reconciled>>

\* Delivery lost: process down, or a 500 / timeout while up. No retry.
Lose(p) ==
  /\ p \in net
  /\ net' = net \ {p}
  /\ lost' = TRUE
  /\ UNCHANGED <<gh, sent, row, file, up, crashes, reconciled>>

Crash ==
  /\ up /\ crashes < MaxCrashes
  /\ up' = FALSE /\ crashes' = crashes + 1
  /\ UNCHANGED <<gh, sent, net, row, file, lost, reconciled>>

\* Backfill against GitHub's current state (backfill.go RunRepo). It runs
\* only for repos whose DB file exists (DiscoverRepoIDs, catalog.go:101).
BackfillRow ==
  IF ~file THEN row
  ELSE IF ~Fix
       THEN IF Truth > 0 THEN [present |-> TRUE, tomb |-> FALSE, ver |-> gh.ver]
            ELSE row                                        \* never deletes
       ELSE IF row.present /\ gh.ver < row.ver THEN row
            ELSE IF ~row.present /\ Truth = 0 THEN row        \* nothing to add
            ELSE [present |-> TRUE, tomb |-> (Truth = 0), ver |-> gh.ver]

Boot ==
  /\ ~up
  /\ row' = BackfillRow
  /\ up' = TRUE
  /\ lost' = FALSE /\ reconciled' = TRUE
  /\ UNCHANGED <<gh, sent, net, file, crashes>>

PeriodicReconcile ==
  /\ Periodic /\ up          \* timer-driven: may run at any time while up
  /\ row' = BackfillRow
  /\ lost' = FALSE /\ reconciled' = TRUE
  /\ UNCHANGED <<gh, sent, net, file, up, crashes>>

Next ==
  \/ Edit \/ Delete \/ Crash \/ Boot \/ PeriodicReconcile
  \/ \E p \in Payload : Redeliver(p) \/ Deliver(p) \/ Lose(p)

Spec == Init /\ [][Next]_vars

-------------------------------------------------------------------------
\* S1 (I2, I3, I4): once every payload sent has been applied and none was
\* lost, the export equals GitHub.
WebhooksConverge == (up /\ net = {} /\ ~lost) => Visible = Truth

\* S2 (I5, I6): right after a reconcile, and for as long as GitHub does not
\* change, the export equals GitHub, whatever stale deliveries arrive.
ReconcileRepairs == reconciled => Visible = Truth

\* S3 (I2): the stored updated_at never moves backwards.
RowVersionMonotone == [][row'.ver >= row.ver]_row

\* L1 (I5): a lost delivery is eventually repaired by some reconcile.
FairSpec == Spec /\ WF_vars(Boot) /\ WF_vars(PeriodicReconcile)
                 /\ \A p \in Payload : WF_vars(Deliver(p))
LostIsRepaired == lost ~> ~lost

\* L2 (I2-I5): once GitHub stops changing, the export ends up equal to
\* GitHub and stays equal, whatever is lost, redelivered or crashed.
Converges == <>[](Visible = Truth)
=============================================================================
