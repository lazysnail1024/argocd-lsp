----------------------------- MODULE IndexCoord -----------------------------
(*
 * Faithful lock-grain TLA+ model of internal/lsp/index_coord.go (workspaceIndex).
 *
 * @go: internal/lsp/index_coord.go:353-1307
 *   - withdraw, enqueue, enqueueAffected, remove, apply, scopeComplete
 *   - process: ReadMeta -> DiskBegin -> DiskRead -> CommitFacts -> DomainRead
 *     -> CommitDiag (with releaseReadLocked inside CommitDiag) -> Complete
 *   - popBatchLocked / runPopped
 *   - advance scanner + wave workers + enqueueReadyDomainLocked
 *
 * Models:
 *   1. Exact lock-release windows and counter conservation (pending, readPending,
 *      scopeReads, scopeInvalid, issues, summaryBytes).
 *   2. Retained file.schema (schemaDiagCount) vs file.diagnostics (diagCount)
 *      across Phase 3 budget overflow and follow-up read=FALSE domain passes
 *      triggered by EnqueueReadyDomain (Round 2 Defect 1: OverflowDiagnosticPreserved
 *      and conditional root.finalDomain to prevent livelock).
 *   3. Non-vacuous state-based ProjectGenSoundness: projEpochSet tracks the
 *      AppProject file set at the last projectGen bump; any mutation to hasProj
 *      without bumping root.projectGen[sc] immediately violates ProjectGenSoundness.
 *   4. Pure quiescent BoundStutter (NEVER fires while any worker is active or
 *      pending work / EnqueueReadyDomain remains, so worker deadlocks cannot be masked).
 *)
EXTENDS Naturals, Integers, FiniteSets, TLC, ToolkitDocuments, ToolkitIndex, ToolkitWorkQueue

CONSTANTS
    URIs,           \* Finite set of canonical YAML file URIs, e.g. {"u1", "u2"}
    Scopes,         \* Finite set of scopes, e.g. {"s1"}
    NoScope,        \* Sentinel scope not in Scopes
    Keys,           \* Finite set of AppProject keys, e.g. {"p1"}
    Workers,        \* Concurrent wave workers in advance(), e.g. {"w1", "w2"}
    MaxSummaryBytes,\* Small finite model bound for indexSummaryBytes
    MaxEventSeq,    \* Finite model bound on external disk/buffer ops
    MaxRev          \* Finite model bound on document revisions

\* Content tags representing file content states:
\*   "proj"      : defines project key p1
\*   "app"       : references project key p1
\*   "projHeavy" : valid AppProject facts, but domain diagnostics exceed budget (Phase 3 overflow!)
Contents == {"proj", "app", "projHeavy"}

BaseBytes == 1
FactsBytes(c) == IF c = "none" THEN 1 ELSE 2
DiagBytes(c)  == IF c = "projHeavy" THEN MaxSummaryBytes + 1 ELSE 1

FactsForContent(c) ==
    IF c = "proj" THEN [digest |-> 1, defs |-> Keys, refs |-> {}, deps |-> {}]
    ELSE IF c = "projHeavy" THEN [digest |-> 3, defs |-> Keys, refs |-> {}, deps |-> {}]
    ELSE IF c = "app"  THEN [digest |-> 2, defs |-> {}, refs |-> Keys, deps |-> {}]
    ELSE EmptyFacts

VARIABLES
    \* External ground truth
    disk,           \* [URI -> [exists: BOOLEAN, content: Contents, scope: Scopes]]
    diskOps,        \* Bounded external disk/buffer mutations
    openBufs,       \* [URI -> [open: BOOLEAN, rev: Nat, content: Contents, scope: Scopes]]

    \* Toolkit primitives inside workspaceIndex
    docs,           \* ToolkitDocuments state
    facts,          \* ToolkitIndex state
    queue,          \* ToolkitWorkQueue state

    \* workspaceIndex locked state (protected by s.mu)
    wsFiles,        \* [URI -> indexedFile record]
    wsOpen,         \* [URI -> [open: BOOLEAN, rev: Nat, content: Contents]]
    root,           \* indexedRoot record
    summaryBytes,   \* Int: s.summaryBytes
    eventSeq,       \* Nat: s.event
    configEvents,   \* Nat: s.configEvents[root]

    \* Concurrent wave workers (runPopped + process PC phases)
    workers,        \* [Workers -> WorkerState]

    \* Ghost set of AppProject-defining URIs recorded at each projectGen bump (state-based ProjectGenSoundness)
    projEpochSet    \* [Scopes -> SUBSET URIs]

vars == <<disk, diskOps, openBufs, docs, facts, queue, wsFiles, wsOpen, root,
          summaryBytes, eventSeq, configEvents, workers, projEpochSet>>

EmptyWSFile ==
    [ present         |-> FALSE,
      scope           |-> NoScope,
      hash            |-> "none",
      rev             |-> 0,
      hasFacts        |-> FALSE,
      hasProj         |-> FALSE,
      incomplete      |-> FALSE,
      err             |-> FALSE,
      workRead        |-> FALSE,
      invalidated     |-> FALSE,
      event           |-> 0,
      bytes           |-> 0,
      seen            |-> 0,
      schemaDiagCount |-> 0,
      diagCount       |-> 0 ]

IdleWorker ==
    [ pc                  |-> "Idle",
      uri                 |-> CHOOSE u \in URIs : TRUE,
      jobTicket           |-> 0,
      read                |-> FALSE,
      readReleased        |-> FALSE,
      readScope           |-> NoScope,
      expectedEvent       |-> 0,
      opened              |-> FALSE,
      bufRev              |-> 0,
      bufContent          |-> "none",
      readTicket          |-> 0,
      hasReadTicket       |-> FALSE,
      snapContent         |-> "none",
      snapRev             |-> 0,
      snapScope           |-> NoScope,
      snapErr             |-> FALSE,
      snapHasFacts        |-> FALSE,
      snapSchemaDiagCount |-> 0,
      domDiagCount        |-> 0,
      domOverflow         |-> FALSE ]

FileOK(f) == f.present /\ ~f.err /\ ~f.incomplete /\ ~f.invalidated

CurrentProjSet(files, sc) ==
    {u \in URIs : files[u].present /\ files[u].scope = sc /\ files[u].hasProj}

NextProjEpochSet(oldRoot, newRoot, newFiles) ==
    [sc \in Scopes |->
        IF newRoot.projectGen[sc] # oldRoot.projectGen[sc]
        THEN CurrentProjSet(newFiles, sc)
        ELSE projEpochSet[sc]]

ScopeComplete(r, cfgEv, sc) ==
    /\ ~r.err
    /\ r.discovered
    /\ r.scanComplete
    /\ r.scopeReads[sc] = 0
    /\ r.scopeInvalid[sc] = 0
    /\ cfgEv = r.configEvent
    /\ r.issues[sc] = 0

ActualSummaryBytes(files) ==
    LET RECURSIVE SumBytes(_)
        SumBytes(S) ==
            IF S = {} THEN 0
            ELSE LET u == CHOOSE x \in S : TRUE
                 IN files[u].bytes + SumBytes(S \ {u})
    IN SumBytes({u \in URIs : files[u].present})

EnqueueLocked(files, q, r, sBytes, u, sc, read, prio) ==
    LET f0 == files[u]
        created == ~f0.present
        f1 == IF created
              THEN [EmptyWSFile EXCEPT
                        !.present = TRUE,
                        !.scope   = sc,
                        !.bytes   = BaseBytes]
              ELSE f0
    IN IF created /\ (sBytes + BaseBytes > MaxSummaryBytes) THEN
           [files |-> files, queue |-> q, root |-> [r EXCEPT !.err = TRUE], summaryBytes |-> sBytes]
       ELSE
           LET sBytes1 == IF created THEN sBytes + BaseBytes ELSE sBytes
               files1  == IF created THEN [files EXCEPT ![u] = f1] ELSE files
               waiting == WQWaiting(q, u)
               putRes  == WQPut(q, URIs, u, prio, Cardinality(URIs) + 1)
           IN IF ~putRes.ok THEN
                  [files |-> files1, queue |-> q, root |-> [r EXCEPT !.err = TRUE], summaryBytes |-> sBytes1]
              ELSE
                  LET effRead == read \/ (f1.rev = 0)
                      addRead == IF effRead /\ ~f1.workRead THEN 1 ELSE 0
                      f2      == [f1 EXCEPT
                                      !.workRead = f1.workRead \/ effRead,
                                      !.seen     = IF effRead THEN MembershipObserve(r.membership) ELSE f1.seen]
                      r1      == [r EXCEPT
                                      !.pending              = r.pending + (IF ~waiting THEN 1 ELSE 0),
                                      !.readPending          = r.readPending + addRead,
                                      !.scopeReads[f1.scope] = r.scopeReads[f1.scope] + addRead]
                  IN [files        |-> [files1 EXCEPT ![u] = f2],
                      queue        |-> putRes.q,
                      root         |-> r1,
                      summaryBytes |-> sBytes1]

RECURSIVE EnqueueAffectedRec(_, _, _, _, _, _)
EnqueueAffectedRec(files, q, r, sBytes, selfUri, affSet) ==
    LET rest == affSet \ {selfUri}
    IN IF rest = {} THEN
           [files |-> files, queue |-> q, root |-> r, summaryBytes |-> sBytes]
       ELSE
           LET u   == CHOOSE x \in rest : TRUE
               sc  == IF files[u].present THEN files[u].scope ELSE disk[u].scope
               res == EnqueueLocked(files, q, r, sBytes, u, sc, FALSE, PrioRelated)
           IN EnqueueAffectedRec(res.files, res.queue, res.root, res.summaryBytes, selfUri, rest \ {u})

RemoveLocked(files, q, idx, r, sBytes, u) ==
    LET old == files[u]
    IN IF ~old.present THEN
           [files |-> files, queue |-> q, facts |-> idx, root |-> r, summaryBytes |-> sBytes]
       ELSE
           LET remIdx  == IndexRemove(idx, URIs, NoScope, u)
               sBytes1 == sBytes - old.bytes
               files1  == [files EXCEPT ![u] = EmptyWSFile]
               w       == IF WQWaiting(q, u) THEN 1 ELSE 0
               wr      == IF (w = 1) /\ old.workRead THEN 1 ELSE 0
               hadIss  == IF old.err \/ old.incomplete THEN 1 ELSE 0
               hadInv  == IF old.invalidated THEN 1 ELSE 0
               r1      == [r EXCEPT
                               !.deferredDomain          = r.deferredDomain \ {u},
                               !.pending                 = r.pending - w,
                               !.readPending             = r.readPending - wr,
                               !.scopeReads[old.scope]   = r.scopeReads[old.scope] - wr,
                               !.issues[old.scope]       = r.issues[old.scope] - hadIss,
                               !.scopeInvalid[old.scope] = r.scopeInvalid[old.scope] - hadInv,
                               !.projectGen[old.scope]   = r.projectGen[old.scope] + (IF old.hasProj THEN 1 ELSE 0)]
               q1      == WQRemove(q, u)
               affRes  == EnqueueAffectedRec(files1, q1, r1, sBytes1, u, remIdx.affected)
           IN [files        |-> affRes.files,
               queue        |-> affRes.queue,
               facts        |-> remIdx.idx,
               root         |-> affRes.root,
               summaryBytes |-> affRes.summaryBytes]

EnqueueReadyDomainEnabled ==
    /\ root.discovered
    /\ ( (root.readPending = 0 /\ root.finalDomain)
         \/ (\E u \in root.deferredDomain : ~wsFiles[u].present \/ root.scopeReads[wsFiles[u].scope] = 0) )

-----------------------------------------------------------------------------
Init ==
    /\ disk = [u \in URIs |-> [exists |-> TRUE, content |-> IF u = "u1" THEN "proj" ELSE "app", scope |-> CHOOSE sc \in Scopes : TRUE]]
    /\ diskOps = 0
    /\ openBufs = [u \in URIs |-> [open |-> FALSE, rev |-> 0, content |-> "none", scope |-> disk[u].scope]]
    /\ docs = DocsInit(URIs, "none")
    /\ facts = IndexInit(URIs, Scopes, NoScope)
    /\ queue = WQInit(URIs)
    /\ wsFiles = [u \in URIs |-> EmptyWSFile]
    /\ wsOpen = [u \in URIs |-> [open |-> FALSE, rev |-> 0, content |-> "none"]]
    /\ LET st == MembershipStart(MembershipInit)
       IN root = [ discovered     |-> FALSE,
                   scanComplete   |-> FALSE,
                   rescan         |-> FALSE,
                   finalDomain    |-> TRUE,
                   passActive     |-> TRUE,
                   pending        |-> 0,
                   readPending    |-> 0,
                   scopeReads     |-> [sc \in Scopes |-> 0],
                   scopeInvalid   |-> [sc \in Scopes |-> 0],
                   issues         |-> [sc \in Scopes |-> 0],
                   projectGen     |-> [sc \in Scopes |-> 0],
                   deferredDomain |-> {},
                   configEvent    |-> 0,
                   membership     |-> st.m,
                   scanPass       |-> st.pass,
                   scannerOpen    |-> TRUE,
                   err            |-> FALSE ]
    /\ summaryBytes = 0
    /\ eventSeq = 0
    /\ configEvents = 0
    /\ workers = [w \in Workers |-> IdleWorker]
    /\ projEpochSet = [sc \in Scopes |-> {}]

-----------------------------------------------------------------------------
\* External Environment & Server-Loop Actions

DiskMutate(u, newContent) ==
    /\ diskOps < MaxEventSeq
    /\ disk[u].exists
    /\ disk[u].content # newContent
    /\ disk' = [disk EXCEPT ![u].content = newContent]
    /\ diskOps' = diskOps + 1
    /\ UNCHANGED <<openBufs, docs, facts, queue, wsFiles, wsOpen, root,
                   summaryBytes, eventSeq, configEvents, workers, projEpochSet>>

DiskDelete(u) ==
    /\ diskOps < MaxEventSeq
    /\ disk[u].exists
    /\ disk' = [disk EXCEPT ![u].exists = FALSE]
    /\ diskOps' = diskOps + 1
    /\ UNCHANGED <<openBufs, docs, facts, queue, wsFiles, wsOpen, root,
                   summaryBytes, eventSeq, configEvents, workers, projEpochSet>>

OpenOrChangeBuffer(u, newContent) ==
    /\ diskOps < MaxEventSeq
    /\ docs.serial < MaxRev
    /\ LET opRes == IF openBufs[u].open
                    THEN DocsChange(docs, u, openBufs[u].rev, newContent, 1, 10, 100)
                    ELSE DocsOpen(docs, URIs, u, newContent, 1, 10, 10, 100)
       IN /\ opRes.ok
          /\ diskOps' = diskOps + 1
          /\ openBufs' = [openBufs EXCEPT ![u] = [open |-> TRUE, rev |-> opRes.rev, content |-> newContent, scope |-> disk[u].scope]]
          /\ LET d1 == DocsInvalidate(opRes.docs, u)
                 f  == wsFiles[u]
             IN IF ~f.present THEN
                    LET enq == EnqueueLocked(wsFiles, queue, root, summaryBytes, u, disk[u].scope, TRUE, PrioRelated)
                    IN /\ docs'         = d1
                       /\ wsFiles'      = enq.files
                       /\ queue'        = enq.queue
                       /\ root'         = enq.root
                       /\ summaryBytes' = enq.summaryBytes
                       /\ UNCHANGED <<facts, eventSeq>>
                ELSE
                    LET ev  == eventSeq + 1
                        f2  == [f EXCEPT
                                    !.event       = ev,
                                    !.invalidated = TRUE,
                                    !.seen        = MembershipObserve(root.membership)]
                        r1  == [root EXCEPT !.scopeInvalid[f.scope] = root.scopeInvalid[f.scope] + (IF ~f.invalidated THEN 1 ELSE 0)]
                        beg == IF f.rev # 0 THEN IndexBegin(facts, URIs, u, f.scope, f.rev, Cardinality(URIs))
                               ELSE [ok |-> TRUE, idx |-> facts]
                    IN /\ docs'         = d1
                       /\ eventSeq'     = ev
                       /\ wsFiles'      = [wsFiles EXCEPT ![u] = f2]
                       /\ root'         = r1
                       /\ facts'        = beg.idx
                       /\ UNCHANGED <<queue, summaryBytes>>
          /\ UNCHANGED <<disk, wsOpen, configEvents, workers, projEpochSet>>

CloseBuffer(u) ==
    /\ diskOps < MaxEventSeq
    /\ openBufs[u].open
    /\ LET clRes == DocsClose(docs, u, "none")
           d1    == DocsInvalidate(clRes.docs, u)
           f     == wsFiles[u]
       IN /\ diskOps' = diskOps + 1
          /\ openBufs' = [openBufs EXCEPT ![u] = [open |-> FALSE, rev |-> 0, content |-> "none", scope |-> disk[u].scope]]
          /\ IF ~f.present THEN
                 LET enq == EnqueueLocked(wsFiles, queue, root, summaryBytes, u, disk[u].scope, TRUE, PrioRelated)
                 IN /\ docs'         = d1
                    /\ wsFiles'      = enq.files
                    /\ queue'        = enq.queue
                    /\ root'         = enq.root
                    /\ summaryBytes' = enq.summaryBytes
                    /\ UNCHANGED <<facts, eventSeq>>
             ELSE
                 LET ev  == eventSeq + 1
                     f2  == [f EXCEPT
                                 !.event       = ev,
                                 !.invalidated = TRUE,
                                 !.seen        = MembershipObserve(root.membership)]
                     r1  == [root EXCEPT !.scopeInvalid[f.scope] = root.scopeInvalid[f.scope] + (IF ~f.invalidated THEN 1 ELSE 0)]
                     beg == IF f.rev # 0 THEN IndexBegin(facts, URIs, u, f.scope, f.rev, Cardinality(URIs))
                            ELSE [ok |-> TRUE, idx |-> facts]
                 IN /\ docs'         = d1
                    /\ eventSeq'     = ev
                    /\ wsFiles'      = [wsFiles EXCEPT ![u] = f2]
                    /\ root'         = r1
                    /\ facts'        = beg.idx
                    /\ UNCHANGED <<queue, summaryBytes>>
          /\ UNCHANGED <<disk, wsOpen, configEvents, workers, projEpochSet>>

WatchedFileEvent(u) ==
    /\ diskOps < MaxEventSeq
    /\ diskOps' = diskOps + 1
    /\ LET d1 == DocsInvalidate(docs, u)
           f  == wsFiles[u]
       IN IF ~f.present THEN
              LET enq == EnqueueLocked(wsFiles, queue, root, summaryBytes, u, disk[u].scope, TRUE, PrioRelated)
              IN /\ docs'         = d1
                 /\ wsFiles'      = enq.files
                 /\ queue'        = enq.queue
                 /\ root'         = enq.root
                 /\ summaryBytes' = enq.summaryBytes
                 /\ UNCHANGED <<facts, eventSeq>>
          ELSE
              LET ev  == eventSeq + 1
                  f2  == [f EXCEPT
                              !.event       = ev,
                              !.invalidated = TRUE,
                              !.seen        = MembershipObserve(root.membership)]
                  r1  == [root EXCEPT !.scopeInvalid[f.scope] = root.scopeInvalid[f.scope] + (IF ~f.invalidated THEN 1 ELSE 0)]
                  beg == IF f.rev # 0 THEN IndexBegin(facts, URIs, u, f.scope, f.rev, Cardinality(URIs))
                         ELSE [ok |-> TRUE, idx |-> facts]
              IN /\ docs'         = d1
                 /\ eventSeq'     = ev
                 /\ wsFiles'      = [wsFiles EXCEPT ![u] = f2]
                 /\ root'         = r1
                 /\ facts'        = beg.idx
                 /\ UNCHANGED <<queue, summaryBytes>>
    /\ UNCHANGED <<disk, openBufs, wsOpen, configEvents, workers, projEpochSet>>

ApplySyncOpen ==
    /\ \E u \in URIs :
        \/ (openBufs[u].open /\ (~wsOpen[u].open \/ ~wsFiles[u].present \/ wsOpen[u].rev # openBufs[u].rev))
        \/ (~openBufs[u].open /\ wsOpen[u].open)
    /\ LET RECURSIVE SyncRec(_, _, _, _, _, _)
           SyncRec(rem, files, q, r, sBytes, curOpen) ==
               IF rem = {} THEN [files |-> files, queue |-> q, root |-> r, summaryBytes |-> sBytes, open |-> curOpen]
               ELSE LET u == CHOOSE x \in rem : TRUE
                        b == openBufs[u]
                        o == wsOpen[u]
                    IN IF b.open THEN
                           LET need == (~o.open) \/ (~files[u].present) \/ (o.rev # b.rev)
                               res  == IF need
                                       THEN EnqueueLocked(files, q, r, sBytes, u, b.scope, TRUE, PrioCurrent)
                                       ELSE [files |-> files, queue |-> q, root |-> r, summaryBytes |-> sBytes]
                               no   == [curOpen EXCEPT ![u] = [open |-> TRUE, rev |-> b.rev, content |-> b.content]]
                           IN SyncRec(rem \ {u}, res.files, res.queue, res.root, res.summaryBytes, no)
                       ELSE IF o.open THEN
                           LET res == EnqueueLocked(files, q, r, sBytes, u, disk[u].scope, TRUE, PrioRelated)
                               no  == [curOpen EXCEPT ![u] = [open |-> FALSE, rev |-> 0, content |-> "none"]]
                           IN SyncRec(rem \ {u}, res.files, res.queue, res.root, res.summaryBytes, no)
                       ELSE
                           SyncRec(rem \ {u}, files, q, r, sBytes, curOpen)
           out == SyncRec(URIs, wsFiles, queue, root, summaryBytes, wsOpen)
       IN /\ wsFiles'      = out.files
          /\ queue'        = out.queue
          /\ root'         = out.root
          /\ summaryBytes' = out.summaryBytes
          /\ wsOpen'       = out.open
          /\ UNCHANGED <<disk, diskOps, openBufs, docs, facts, eventSeq, configEvents, workers, projEpochSet>>

ScannerDiscover(u) ==
    /\ root.scannerOpen
    /\ ~WQHasBacklog(queue, URIs, Cardinality(URIs))
    /\ disk[u].exists
    /\ (~wsFiles[u].present \/ ~MembershipSeen(root.membership, wsFiles[u].seen))
    /\ LET enq == EnqueueLocked(wsFiles, queue, root, summaryBytes, u, disk[u].scope, TRUE, PrioBackground)
       IN /\ wsFiles'      = enq.files
          /\ queue'        = enq.queue
          /\ root'         = enq.root
          /\ summaryBytes' = enq.summaryBytes
          /\ UNCHANGED <<disk, diskOps, openBufs, docs, facts, wsOpen, eventSeq, configEvents, workers, projEpochSet>>

ScannerFinish ==
    /\ root.scannerOpen
    /\ \A u \in URIs : disk[u].exists => (wsFiles[u].present /\ MembershipSeen(root.membership, wsFiles[u].seen))
    /\ LET fin == MembershipFinish(root.membership, root.scanPass, TRUE)
           r1  == [root EXCEPT
                       !.discovered   = TRUE,
                       !.scanComplete = TRUE,
                       !.scannerOpen  = FALSE,
                       !.membership   = fin.m]
           missing == IF fin.ok
                      THEN {u \in URIs : wsFiles[u].present /\ ~wsOpen[u].open /\ MembershipMissing(fin.m, root.scanPass, wsFiles[u].seen)}
                      ELSE {}
           RECURSIVE SweepRec(_, _, _, _, _, _)
           SweepRec(S, files, q, idx, r, sBytes) ==
               IF S = {} THEN [files |-> files, queue |-> q, facts |-> idx, root |-> r, summaryBytes |-> sBytes]
               ELSE LET u   == CHOOSE x \in S : TRUE
                        res == RemoveLocked(files, q, idx, r, sBytes, u)
                    IN SweepRec(S \ {u}, res.files, res.queue, res.facts, res.root, res.summaryBytes)
           sw == SweepRec(missing, wsFiles, queue, facts, r1, summaryBytes)
       IN /\ wsFiles'      = sw.files
          /\ queue'        = sw.queue
          /\ facts'        = sw.facts
          /\ root'         = sw.root
          /\ summaryBytes' = sw.summaryBytes
          /\ projEpochSet' = NextProjEpochSet(root, sw.root, sw.files)
          /\ UNCHANGED <<disk, diskOps, openBufs, docs, wsOpen, eventSeq, configEvents, workers>>

-----------------------------------------------------------------------------
\* Wave Worker Multi-Phase Execution (Exact Lock Grain of index_coord.go:783-1064)

WorkerPop(w, u) ==
    /\ workers[w].pc = "Idle"
    /\ u \in WQPoppable(queue, URIs)
    /\ LET popRes == WQPop(queue, u)
           f      == wsFiles[u]
       IN /\ queue' = popRes.q
          /\ IF f.present THEN
                 /\ wsFiles' = [wsFiles EXCEPT ![u].workRead = FALSE]
                 /\ workers' = [workers EXCEPT ![w] =
                                    [IdleWorker EXCEPT
                                        !.pc           = "ReadMeta",
                                        !.uri          = u,
                                        !.jobTicket    = popRes.ticket,
                                        !.read         = f.workRead,
                                        !.readReleased = FALSE,
                                        !.readScope    = f.scope]]
             ELSE
                 /\ UNCHANGED wsFiles
                 /\ workers' = [workers EXCEPT ![w] =
                                    [IdleWorker EXCEPT
                                        !.pc           = "ReadMeta",
                                        !.uri          = u,
                                        !.jobTicket    = popRes.ticket,
                                        !.read         = FALSE,
                                        !.readReleased = FALSE,
                                        !.readScope    = NoScope]]
          /\ UNCHANGED <<disk, diskOps, openBufs, docs, facts, wsOpen, root,
                         summaryBytes, eventSeq, configEvents, projEpochSet>>

WorkerReadMeta(w) ==
    /\ workers[w].pc = "ReadMeta"
    /\ LET u == workers[w].uri
           f == wsFiles[u]
           o == wsOpen[u]
       IN IF ~f.present THEN
              workers' = [workers EXCEPT ![w].pc = "Complete"]
          ELSE
              LET needRead == workers[w].read \/ (f.rev = 0)
              IN workers' = [workers EXCEPT ![w] =
                                 [@ EXCEPT
                                     !.pc                  = IF needRead THEN "DiskBegin" ELSE "DomainRead",
                                     !.expectedEvent       = f.event,
                                     !.opened              = o.open,
                                     !.bufRev              = o.rev,
                                     !.bufContent          = o.content,
                                     !.snapScope           = f.scope,
                                     !.snapContent         = f.hash,
                                     !.snapRev             = f.rev,
                                     !.snapHasFacts        = f.hasFacts,
                                     !.snapSchemaDiagCount = f.schemaDiagCount]]
    /\ UNCHANGED <<disk, diskOps, openBufs, docs, facts, queue, wsFiles, wsOpen, root,
                   summaryBytes, eventSeq, configEvents, projEpochSet>>

WorkerDiskBegin(w) ==
    /\ workers[w].pc = "DiskBegin"
    /\ LET st == workers[w]
           u  == st.uri
       IN IF st.opened THEN
              IF ~docs.open[u].present \/ docs.open[u].rev # st.bufRev THEN
                  /\ workers' = [workers EXCEPT ![w].pc = "Complete"]
                  /\ UNCHANGED docs
              ELSE
                  /\ workers' = [workers EXCEPT ![w] =
                                     [@ EXCEPT
                                         !.pc          = "CommitFacts",
                                         !.snapContent = st.bufContent,
                                         !.snapRev     = st.bufRev,
                                         !.snapErr     = FALSE]]
                  /\ UNCHANGED docs
          ELSE
              /\ docs.serial < MaxRev
              /\ LET beg == DocsBeginRead(docs, URIs, u, 10)
                 IN IF ~beg.ok THEN
                        IF beg.err = "ErrOverlay" THEN
                            /\ workers' = [workers EXCEPT ![w].pc = "Complete"]
                            /\ UNCHANGED docs
                        ELSE
                            /\ workers' = [workers EXCEPT ![w] = [@ EXCEPT !.pc = "CommitFacts", !.snapErr = TRUE]]
                            /\ UNCHANGED docs
                    ELSE
                        /\ docs' = beg.docs
                        /\ workers' = [workers EXCEPT ![w] =
                                           [@ EXCEPT
                                               !.pc            = "DiskRead",
                                               !.readTicket    = beg.ticket,
                                               !.hasReadTicket = TRUE]]
    /\ UNCHANGED <<disk, diskOps, openBufs, facts, queue, wsFiles, wsOpen, root,
                   summaryBytes, eventSeq, configEvents, projEpochSet>>

WorkerDiskRead(w) ==
    /\ workers[w].pc = "DiskRead"
    /\ LET st == workers[w]
           u  == st.uri
       IN IF ~disk[u].exists THEN
              LET disc == DocsDiscardRead(docs, u, st.readTicket)
              IN /\ docs' = disc.docs
                 /\ IF wsFiles[u].present /\ wsFiles[u].event = st.expectedEvent THEN
                        LET rem == RemoveLocked(wsFiles, queue, facts, root, summaryBytes, u)
                        IN /\ wsFiles'      = rem.files
                           /\ queue'        = rem.queue
                           /\ facts'        = rem.facts
                           /\ root'         = rem.root
                           /\ summaryBytes' = rem.summaryBytes
                           /\ projEpochSet' = NextProjEpochSet(root, rem.root, rem.files)
                    ELSE
                        UNCHANGED <<wsFiles, queue, facts, root, summaryBytes, projEpochSet>>
                 /\ workers' = [workers EXCEPT ![w] = [@ EXCEPT !.pc = "Complete", !.hasReadTicket = FALSE]]
          ELSE
              LET pub == DocsPublishRead(docs, u, st.readTicket, 1, 10)
              IN /\ docs' = pub.docs
                 /\ IF ~pub.ok THEN
                        IF pub.err = "ErrStale" THEN
                            workers' = [workers EXCEPT ![w] = [@ EXCEPT !.pc = "Complete", !.hasReadTicket = FALSE]]
                        ELSE
                            workers' = [workers EXCEPT ![w] = [@ EXCEPT !.pc = "CommitFacts", !.hasReadTicket = FALSE, !.snapErr = TRUE]]
                    ELSE
                        workers' = [workers EXCEPT ![w] =
                                        [@ EXCEPT
                                            !.pc            = "CommitFacts",
                                            !.hasReadTicket = FALSE,
                                            !.snapContent   = disk[u].content,
                                            !.snapRev       = pub.rev,
                                            !.snapScope     = disk[u].scope,
                                            !.snapErr       = FALSE]]
                 /\ UNCHANGED <<wsFiles, queue, facts, root, summaryBytes, projEpochSet>>
    /\ UNCHANGED <<disk, diskOps, openBufs, wsOpen, eventSeq, configEvents>>

WorkerCommitFacts(w) ==
    /\ workers[w].pc = "CommitFacts"
    /\ LET st  == workers[w]
           u   == st.uri
           cur == wsFiles[u]
       IN IF ~cur.present \/ cur.event # st.expectedEvent THEN
              /\ workers' = [workers EXCEPT ![w].pc = "Complete"]
              /\ UNCHANGED <<wsFiles, queue, facts, root, summaryBytes, projEpochSet>>
          ELSE
              LET same       == (~st.snapErr) /\ (~cur.err) /\ (cur.hash = st.snapContent) /\ (cur.scope = st.snapScope) /\ cur.hasFacts
                  newFacts   == FactsForContent(st.snapContent)
                  newBytes   == BaseBytes + FactsBytes(st.snapContent)
                  budgetFail == (~st.snapErr) /\ (summaryBytes - cur.bytes + newBytes > MaxSummaryBytes)
                  err1       == st.snapErr \/ budgetFail
                  idxRes == IF err1 THEN
                                LET r0 == IndexRemove(facts, URIs, NoScope, u)
                                IN [err |-> TRUE, affected |-> r0.affected, idx |-> r0.idx]
                            ELSE
                                LET beg == IndexBegin(facts, URIs, u, st.snapScope, st.snapRev, Cardinality(URIs))
                                IN IF ~beg.ok THEN
                                       LET r0 == IndexRemove(facts, URIs, NoScope, u)
                                       IN [err |-> TRUE, affected |-> r0.affected, idx |-> r0.idx]
                                   ELSE IF same THEN
                                       LET reu == IndexReuse(beg.idx, NoScope, u, beg.ticket)
                                       IN IF reu.ok THEN [err |-> FALSE, affected |-> reu.affected, idx |-> reu.idx]
                                          ELSE LET r0 == IndexRemove(beg.idx, URIs, NoScope, u)
                                               IN [err |-> TRUE, affected |-> r0.affected, idx |-> r0.idx]
                                   ELSE
                                       LET com == IndexCommit(beg.idx, URIs, NoScope, u, beg.ticket, newFacts)
                                       IN IF com.ok THEN [err |-> FALSE, affected |-> com.affected, idx |-> com.idx]
                                          ELSE LET r0 == IndexRemove(beg.idx, URIs, NoScope, u)
                                               IN [err |-> TRUE, affected |-> r0.affected, idx |-> r0.idx]
                  finalErr    == idxRes.err
                  finalInc    == finalErr
                  finalBytes  == IF finalErr THEN BaseBytes ELSE newBytes
                  finalProj   == (~finalErr) /\ (st.snapContent \in {"proj", "projHeavy"})
                  finalSchema == IF finalErr THEN 1 ELSE IF st.snapContent = "projHeavy" THEN 1 ELSE 0
                  nf          == [ present         |-> TRUE,
                                   scope           |-> st.snapScope,
                                   hash            |-> st.snapContent,
                                   rev             |-> st.snapRev,
                                   hasFacts        |-> ~finalErr,
                                   hasProj         |-> finalProj,
                                   incomplete      |-> finalInc,
                                   err             |-> finalErr,
                                   workRead        |-> cur.workRead,
                                   invalidated     |-> FALSE,
                                   event           |-> st.expectedEvent,
                                   bytes           |-> finalBytes,
                                   seen            |-> MembershipObserve(root.membership),
                                   schemaDiagCount |-> finalSchema,
                                   diagCount       |-> 0 ]
                  oldIss     == IF cur.err \/ cur.incomplete THEN 1 ELSE 0
                  newIss     == IF finalErr \/ finalInc THEN 1 ELSE 0
                  oldInv     == IF cur.invalidated THEN 1 ELSE 0
                  projChg    == IF (~same) /\ (cur.hasProj \/ finalProj) THEN 1 ELSE 0
                  r1         == [root EXCEPT
                                     !.issues[cur.scope]       = root.issues[cur.scope] - oldIss,
                                     !.scopeInvalid[cur.scope] = root.scopeInvalid[cur.scope] - oldInv]
                  r2         == [r1 EXCEPT
                                     !.issues[nf.scope]        = r1.issues[nf.scope] + newIss,
                                     !.projectGen[nf.scope]    = r1.projectGen[nf.scope] + projChg,
                                     !.finalDomain             = r1.finalDomain \/ (cur.incomplete # finalInc) \/ (cur.err # finalErr)]
                  files1     == [wsFiles EXCEPT ![u] = nf]
                  sBytes1    == summaryBytes + finalBytes - cur.bytes
                  affRes     == EnqueueAffectedRec(files1, queue, r2, sBytes1, u, idxRes.affected)
              IN /\ wsFiles'      = affRes.files
                 /\ queue'        = affRes.queue
                 /\ facts'        = idxRes.idx
                 /\ root'         = affRes.root
                 /\ summaryBytes' = affRes.summaryBytes
                 /\ projEpochSet' = NextProjEpochSet(root, affRes.root, affRes.files)
                 /\ workers'      = [workers EXCEPT ![w] =
                                         [@ EXCEPT
                                             !.pc                  = "DomainRead",
                                             !.snapErr             = finalErr,
                                             !.snapHasFacts        = ~finalErr,
                                             !.snapSchemaDiagCount = finalSchema]]
    /\ UNCHANGED <<disk, diskOps, openBufs, docs, wsOpen, eventSeq, configEvents>>

\* Phase 2: s.domain() (index_coord.go:741-775)
\* Critically mirrors L742-744: when summary.Documents is empty (~snapHasFacts), returns file.schema directly!
WorkerDomainRead(w) ==
    /\ workers[w].pc = "DomainRead"
    /\ LET st == workers[w]
       IN workers' = [workers EXCEPT ![w] =
                          [@ EXCEPT
                              !.pc           = "CommitDiag",
                              !.domDiagCount = IF ~st.snapHasFacts THEN st.snapSchemaDiagCount
                                               ELSE IF st.snapContent = "projHeavy" THEN 1
                                               ELSE 0,
                              !.domOverflow  = st.snapHasFacts /\ (st.snapContent = "projHeavy")]]
    /\ UNCHANGED <<disk, diskOps, openBufs, docs, facts, queue, wsFiles, wsOpen, root,
                   summaryBytes, eventSeq, configEvents, projEpochSet>>

\* Phase 3: CommitDiag under s.mu.Lock (index_coord.go:960-990)
\* Fixed Round 2 Defect 1:
\*   - Preserves overflow diagnostic in BOTH schemaDiagCount and diagCount so subsequent
\*     EnqueueReadyDomain read=FALSE passes never wipe the error diagnostic.
\*   - Only sets root.finalDomain = TRUE when state actually transitioned
\*     (~cur.incomplete \/ ~cur.err \/ cur.hasProj), preventing livelock under persistent budget pressure.
WorkerCommitDiag(w) ==
    /\ workers[w].pc = "CommitDiag"
    /\ LET st  == workers[w]
           u   == st.uri
           cur == wsFiles[u]
           rel == st.read /\ (~st.readReleased) /\ (st.readScope # NoScope)
           ReleaseInRoot(r) ==
               IF rel THEN [r EXCEPT
                                !.readPending              = r.readPending - 1,
                                !.scopeReads[st.readScope] = r.scopeReads[st.readScope] - 1]
               ELSE r
       IN IF ~cur.present \/ cur.event # st.expectedEvent \/ cur.invalidated THEN
              /\ root'    = ReleaseInRoot(root)
              /\ workers' = [workers EXCEPT ![w] = [@ EXCEPT !.pc = "Complete", !.readReleased = st.readReleased \/ rel]]
              /\ UNCHANGED <<wsFiles, queue, facts, summaryBytes, projEpochSet>>
          ELSE
              LET dBytes   == IF cur.err THEN 0
                              ELSE IF st.domOverflow THEN MaxSummaryBytes + 1
                              ELSE IF st.domDiagCount > 0 THEN 1 ELSE 0
                  newBytes == BaseBytes + (IF cur.hasFacts THEN FactsBytes(cur.hash) ELSE 0) + dBytes
                  overflow == st.domOverflow \/ ((~cur.err) /\ (summaryBytes - cur.bytes + newBytes > MaxSummaryBytes))
              IN IF overflow THEN
                     LET remIdx  == IndexRemove(facts, URIs, NoScope, u)
                         wasOK   == (~cur.incomplete) /\ (~cur.err)
                         changed == (~cur.incomplete) \/ (~cur.err) \/ cur.hasProj
                         nf      == [cur EXCEPT
                                         !.hasFacts        = FALSE,
                                         !.hasProj         = FALSE,
                                         !.err             = TRUE,
                                         !.incomplete      = TRUE,
                                         !.bytes           = BaseBytes,
                                         !.schemaDiagCount = 1,
                                         !.diagCount       = 1]
                         r1      == [root EXCEPT
                                         !.issues[cur.scope]     = root.issues[cur.scope] + (IF wasOK THEN 1 ELSE 0),
                                         !.projectGen[cur.scope] = root.projectGen[cur.scope] + (IF cur.hasProj THEN 1 ELSE 0),
                                         !.finalDomain           = root.finalDomain \/ changed]
                         files1  == [wsFiles EXCEPT ![u] = nf]
                         sBytes1 == summaryBytes + BaseBytes - cur.bytes
                         affRes  == EnqueueAffectedRec(files1, queue, r1, sBytes1, u, remIdx.affected)
                         r2      == ReleaseInRoot(affRes.root)
                     IN /\ wsFiles'      = affRes.files
                        /\ queue'        = affRes.queue
                        /\ facts'        = remIdx.idx
                        /\ root'         = r2
                        /\ summaryBytes' = affRes.summaryBytes
                        /\ projEpochSet' = NextProjEpochSet(root, r2, affRes.files)
                        /\ workers'      = [workers EXCEPT ![w] = [@ EXCEPT !.pc = "Complete", !.readReleased = st.readReleased \/ rel]]
                 ELSE
                     LET nf      == [cur EXCEPT !.bytes = newBytes, !.diagCount = st.domDiagCount]
                         sBytes1 == summaryBytes + newBytes - cur.bytes
                         r0      == ReleaseInRoot(root)
                         defer   == r0.discovered /\ (r0.scopeReads[cur.scope] > 0)
                         r1      == IF defer THEN [r0 EXCEPT !.deferredDomain = r0.deferredDomain \cup {u}] ELSE r0
                     IN /\ wsFiles'      = [wsFiles EXCEPT ![u] = nf]
                        /\ root'         = r1
                        /\ summaryBytes' = sBytes1
                        /\ workers'      = [workers EXCEPT ![w] = [@ EXCEPT !.pc = "Complete", !.readReleased = st.readReleased \/ rel]]
                        /\ UNCHANGED <<queue, facts, projEpochSet>>
    /\ UNCHANGED <<disk, diskOps, openBufs, docs, wsOpen, eventSeq, configEvents>>

WorkerComplete(w) ==
    /\ workers[w].pc = "Complete"
    /\ LET st  == workers[w]
           u   == st.uri
           rel == st.read /\ (~st.readReleased) /\ (st.readScope # NoScope)
           r1  == IF st.readScope # NoScope
                  THEN [root EXCEPT
                            !.pending                  = root.pending - 1,
                            !.readPending              = root.readPending - (IF rel THEN 1 ELSE 0),
                            !.scopeReads[st.readScope] = root.scopeReads[st.readScope] - (IF rel THEN 1 ELSE 0)]
                  ELSE root
           comp == WQComplete(queue, u, st.jobTicket)
       IN /\ root'    = r1
          /\ queue'   = comp.q
          /\ workers' = [workers EXCEPT ![w] = IdleWorker]
    /\ UNCHANGED <<disk, diskOps, openBufs, docs, facts, wsFiles, wsOpen,
                   summaryBytes, eventSeq, configEvents, projEpochSet>>

\* enqueueReadyDomainLocked (index_coord.go:1278-1307)
EnqueueReadyDomain ==
    /\ EnqueueReadyDomainEnabled
    /\ LET r0      == IF root.readPending = 0 /\ root.finalDomain
                      THEN [root EXCEPT !.finalDomain = FALSE]
                      ELSE root
           finSet  == IF root.readPending = 0 /\ root.finalDomain
                      THEN {u \in URIs : wsFiles[u].present /\ (wsFiles[u].hasFacts \/ wsFiles[u].schemaDiagCount > 0 \/ wsFiles[u].incomplete \/ wsOpen[u].open)}
                      ELSE {}
           defDone == {u \in root.deferredDomain : ~wsFiles[u].present \/ root.scopeReads[wsFiles[u].scope] = 0}
           defEnq  == {u \in defDone : wsFiles[u].present}
           r1      == [r0 EXCEPT !.deferredDomain = r0.deferredDomain \ defDone]
           toEnq   == finSet \cup defEnq
           RECURSIVE EnqSet(_, _, _, _, _)
           EnqSet(S, files, q, r, sBytes) ==
               IF S = {} THEN [files |-> files, queue |-> q, root |-> r, summaryBytes |-> sBytes]
               ELSE LET u   == CHOOSE x \in S : TRUE
                        res == EnqueueLocked(files, q, r, sBytes, u, files[u].scope, FALSE, PrioBackground)
                    IN EnqSet(S \ {u}, res.files, res.queue, res.root, res.summaryBytes)
           out == EnqSet(toEnq, wsFiles, queue, r1, summaryBytes)
       IN /\ wsFiles'      = out.files
          /\ queue'        = out.queue
          /\ root'         = out.root
          /\ summaryBytes' = out.summaryBytes
          /\ UNCHANGED <<disk, diskOps, openBufs, docs, facts, wsOpen, eventSeq, configEvents, workers, projEpochSet>>

\* Pure quiescent stutter ONLY: NEVER enabled while any worker is mid-flight, scanner is open,
\* queue has pending items, or EnqueueReadyDomain is enabled! Genuine deadlocks are never masked.
BoundStutter ==
    /\ root.pending = 0
    /\ ~root.scannerOpen
    /\ ~EnqueueReadyDomainEnabled
    /\ \A w \in Workers : workers[w].pc = "Idle"
    /\ UNCHANGED vars

Next ==
    \/ \E u \in URIs, c \in Contents : DiskMutate(u, c)
    \/ \E u \in URIs : DiskDelete(u)
    \/ \E u \in URIs, c \in Contents : OpenOrChangeBuffer(u, c)
    \/ \E u \in URIs : CloseBuffer(u)
    \/ \E u \in URIs : WatchedFileEvent(u)
    \/ ApplySyncOpen
    \/ \E u \in URIs : ScannerDiscover(u)
    \/ ScannerFinish
    \/ \E w \in Workers, u \in URIs : WorkerPop(w, u)
    \/ \E w \in Workers : WorkerReadMeta(w)
    \/ \E w \in Workers : WorkerDiskBegin(w)
    \/ \E w \in Workers : WorkerDiskRead(w)
    \/ \E w \in Workers : WorkerCommitFacts(w)
    \/ \E w \in Workers : WorkerDomainRead(w)
    \/ \E w \in Workers : WorkerCommitDiag(w)
    \/ \E w \in Workers : WorkerComplete(w)
    \/ EnqueueReadyDomain
    \/ BoundStutter

WorkerSym == Permutations(Workers)

\* Widened CI exploration constraint covering full 2-URI initial scan (facts.gen = 4),
\* post-scan edit to projHeavy (facts.gen = 5..7), Phase 3 overflow IndexRemove (facts.gen = 8),
\* EnqueueReadyDomain read=FALSE follow-up pass, and quiescent convergence!
StateConstraint ==
    /\ queue.nextTkt <= 10
    /\ docs.serial <= 4
    /\ facts.gen <= 9

\* CI action constraint: avoids redundant no-op external edits and keeps 2-URI / 2-worker
\* exhaustive BFS fast without cutting off any mid-flight worker or Phase 3 overflow + EnqueueReadyDomain path.
CIActionConstraint ==
    \/ diskOps' = diskOps
    \/ ( /\ root.discovered
         /\ (openBufs'["u1"].open => openBufs'["u1"].content \in {"projHeavy", "app"})
         /\ (openBufs'["u2"].open => openBufs'["u2"].content = "proj") )

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

CountersNonNegative ==
    /\ root.pending >= 0
    /\ root.readPending >= 0
    /\ summaryBytes >= 0
    /\ \A sc \in Scopes :
        /\ root.scopeReads[sc] >= 0
        /\ root.scopeInvalid[sc] >= 0
        /\ root.issues[sc] >= 0

SummaryBytesExact ==
    summaryBytes = ActualSummaryBytes(wsFiles)

ScopeInvalidExact ==
    \A sc \in Scopes :
        root.scopeInvalid[sc] = Cardinality({u \in URIs : wsFiles[u].present /\ wsFiles[u].scope = sc /\ wsFiles[u].invalidated})

IssuesExact ==
    \A sc \in Scopes :
        root.issues[sc] = Cardinality({u \in URIs : wsFiles[u].present /\ wsFiles[u].scope = sc /\ (wsFiles[u].err \/ wsFiles[u].incomplete)})

PendingExact ==
    LET waitingFiles   == Cardinality({u \in URIs : wsFiles[u].present /\ WQWaiting(queue, u)})
        runningWorkers == Cardinality({w \in Workers : workers[w].pc # "Idle" /\ workers[w].readScope # NoScope})
    IN root.pending = waitingFiles + runningWorkers

ReadPendingExact ==
    LET waitingReads(sc) == Cardinality({u \in URIs : wsFiles[u].present /\ wsFiles[u].scope = sc /\ WQWaiting(queue, u) /\ wsFiles[u].workRead})
        runningReads(sc) == Cardinality({w \in Workers : workers[w].pc # "Idle" /\ workers[w].read /\ ~workers[w].readReleased /\ workers[w].readScope = sc})
    IN /\ \A sc \in Scopes : root.scopeReads[sc] = waitingReads(sc) + runningReads(sc)
       /\ root.readPending = Cardinality({u \in URIs : wsFiles[u].present /\ WQWaiting(queue, u) /\ wsFiles[u].workRead})
                             + Cardinality({w \in Workers : workers[w].pc # "Idle" /\ workers[w].read /\ ~workers[w].readReleased /\ workers[w].readScope # NoScope})

NoPrematureScopeComplete ==
    \A sc \in Scopes :
        ScopeComplete(root, configEvents, sc) =>
            ~(\E w \in Workers :
                /\ workers[w].pc \in {"DomainRead", "CommitDiag"}
                /\ wsFiles[workers[w].uri].present
                /\ wsFiles[workers[w].uri].scope = sc
                /\ wsFiles[workers[w].uri].event = workers[w].expectedEvent
                /\ ~wsFiles[workers[w].uri].invalidated
                /\ ~wsFiles[workers[w].uri].err
                /\ (summaryBytes - wsFiles[workers[w].uri].bytes
                    + BaseBytes + FactsBytes(wsFiles[workers[w].uri].hash)
                    + DiagBytes(wsFiles[workers[w].uri].hash) > MaxSummaryBytes))

IdleQueueConsistent ==
    (root.pending = 0 /\ ~root.scannerOpen) =>
        (\A u \in URIs : ~WQPending(queue, u))

\* State-based ProjectGenSoundness (non-vacuous): whenever AppProject membership changes,
\* root.projectGen[sc] MUST have advanced!
ProjectGenSoundness ==
    \A sc \in Scopes : CurrentProjSet(wsFiles, sc) = projEpochSet[sc]

\* Round 2 Defect 1: Error files (including Phase 3 overflow) MUST retain non-empty schema
\* diagnostics and NEVER have their published diagnostics wiped to 0 by follow-up EnqueueReadyDomain passes!
OverflowDiagnosticPreserved ==
    \A u \in URIs :
        (wsFiles[u].present /\ wsFiles[u].err /\ ~wsFiles[u].invalidated) =>
            /\ wsFiles[u].schemaDiagCount > 0
            /\ ((\A w \in Workers : ~(workers[w].pc # "Idle" /\ workers[w].uri = u)) /\ ~WQWaiting(queue, u)
                => wsFiles[u].diagCount > 0)

=============================================================================
