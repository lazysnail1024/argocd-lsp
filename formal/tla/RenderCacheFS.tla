--------------------------- MODULE RenderCacheFS ----------------------------
(*
 * Faithful syscall-grain TLA+ model of internal/rendercache/cache.go:
 *   - Staged Create(): Mkdir(.creating-<nonce>) -> write unsealed manifest ->
 *     atomic Rename(.creating-<nonce>, chart-<nonce>) (active Create NEVER
 *     exposes an empty markerless chart-<nonce> directory).
 *   - Write("generated.yaml") -> split Seal() (.write-* create/finish + Rename
 *     + crash point) OR split Abort() (.write-* Removing=TRUE create/finish +
 *     Rename + unlink + crash points).
 *   - inspect(): strict manifest-backed ownership (NEVER accepts empty
 *     markerless chart-<32hex> directories; accepts sealed entries, on-disk
 *     Removing=TRUE entries, and unsealed entries with a complete identity-
 *     matching Removing=TRUE or Sealed=TRUE .write-<nonce> temp file; fails
 *     closed on empty/partial .write-* over an unsealed entry to preserve
 *     ZeroUnsealedDeletion).
 *   - Remove(): split writeMarkerForRemove (CreateWriteTemp + FinishWriteTemp +
 *     RenameWriteTemp) with crash points and same-UID adversary actions
 *     (including AdvCreateExternalEmptyDir!).
 *
 * @go: internal/rendercache/cache.go:234-1058
 *
 * Honest POSIX / fail-closed boundaries (explicitly tracked, never hidden):
 *   - posixUnlinkToctou: same-UID swap strictly inside the verifyFile -> unlinkat
 *     kernel window.
 *   - partialUnsealedTempCrash: crash while writing 0-byte/partial .write-* over
 *     an unsealed entry (indistinguishable from live Store.Write overwrite; fails
 *     closed to preserve ZeroUnsealedDeletion).
 *   - emptyDirAfterMarkerCrash: crash in the 1-syscall window between
 *     unlink(cache-manifest.json) and rmdir(chart-<nonce>) (no manifest proof
 *     remains; inspect/List/Remove fail closed to prevent deleting external empty
 *     chart-<32hex> directories).
 *)
EXTENDS Naturals, FiniteSets, FilesystemModel

CONSTANTS
    MaxInodeId,       \* e.g. 10
    AllowSameUIDSwap  \* BOOLEAN: TRUE in CI to actively exercise swap adversary

StageDirName == ".creating-1"
EntryName    == "chart-1"
GenName      == "generated.yaml"
MarkerFile   == "cache-manifest.json"
WTempFile    == ".write-w"
RTempFile    == ".write-r1"
RTempFile2   == ".write-r2"
ForeignFile  == "user.txt"
BaseDirInode == 1
UserInode    == 2

Names == {StageDirName, EntryName, GenName, MarkerFile, WTempFile, RTempFile, RTempFile2, ForeignFile}

VARIABLES
    inodes,
    nextInode,
    crashUsed,
    advUsed,
    tampered,

    \* Writer process (CreateStage -> WriteStageMarker -> PublishDir -> WriteGen -> SealTemp/Sealed OR Abort*)
    wPC,
    wDirInode,
    wGenInode,
    wGenHash,
    wMarkerInode,
    wMarkerHash,
    wTempInode,

    \* Remover process (Inspect -> CreateWriteTemp -> FinishWriteTemp -> RenameWriteTemp -> VerifyTemp -> RemoveTemp -> VerifyGen -> RemoveGen -> VerifyMarker -> RemoveMarker -> CheckEmpty -> RemoveDir)
    rPC,
    rDirInode,
    rGenInode,
    rGenHash,
    rTempInode,
    rTempHash,
    rMarkerInode,
    rMarkerHash,
    rRecoverSealed,   \* TRUE if inspect recovered a Store.Seal() pre-rename Sealed=TRUE .write-* temp

    \* Safety violation latches & honest boundary trackers
    deletedUnownedBeforeVerify,
    posixUnlinkToctou,
    deletedUnsealed,
    orphanedCorrupt,
    partialUnsealedTempCrash,
    emptyDirAfterMarkerCrash

vars == <<inodes, nextInode, crashUsed, advUsed, tampered,
          wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
          rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
          deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
          partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

EmptyDirContent == [n \in Names |-> 0]
DeadInode == [kind |-> KindFile, owned |-> FALSE, content |-> "none", dirMap |-> EmptyDirContent, alive |-> FALSE]

Init ==
    /\ inodes = [id \in 1..MaxInodeId |->
                    IF id = BaseDirInode THEN
                        [kind |-> KindDir, owned |-> TRUE, content |-> "base", dirMap |-> EmptyDirContent, alive |-> TRUE]
                    ELSE IF id = UserInode THEN
                        [kind |-> KindFile, owned |-> FALSE, content |-> "precious", dirMap |-> EmptyDirContent, alive |-> TRUE]
                    ELSE DeadInode]
    /\ nextInode = 3
    /\ crashUsed = FALSE
    /\ advUsed = FALSE
    /\ tampered = FALSE
    /\ wPC = "Idle"
    /\ wDirInode = 0
    /\ wGenInode = 0
    /\ wGenHash = "none"
    /\ wMarkerInode = 0
    /\ wMarkerHash = "none"
    /\ wTempInode = 0
    /\ rPC = "Idle"
    /\ rDirInode = 0
    /\ rGenInode = 0
    /\ rGenHash = "none"
    /\ rTempInode = 0
    /\ rTempHash = "none"
    /\ rMarkerInode = 0
    /\ rMarkerHash = "none"
    /\ rRecoverSealed = FALSE
    /\ deletedUnownedBeforeVerify = FALSE
    /\ posixUnlinkToctou = FALSE
    /\ deletedUnsealed = FALSE
    /\ orphanedCorrupt = FALSE
    /\ partialUnsealedTempCrash = FALSE
    /\ emptyDirAfterMarkerCrash = FALSE

ValidTempForExpected(inTbl, tId, expPrefixTag, allowExactSealed) ==
    \/ tId = 0
    \/ /\ IsRegularFile(inTbl, tId)
       /\ \/ inTbl[tId].content \in {"tmp:empty", "tmp:partial", expPrefixTag}
          \/ (allowExactSealed /\ inTbl[tId].content = "sealed:h0")

\* Predicate: would a fresh inspect() + Remove() accept EntryName right now?
\* Strictly matches fixed internal/rendercache/cache.go:inspect()!
\* NOTE: Empty markerless chart-<nonce> is NEVER accepted!
InspectWouldAccept(inTbl) ==
    LET dId == RootLookup(inTbl, BaseDirInode, EntryName)
    IN /\ IsPlainDir(inTbl, dId)
       /\ LET mId   == RootLookup(inTbl, dId, MarkerFile)
              gId   == RootLookup(inTbl, dId, GenName)
              wtId  == RootLookup(inTbl, dId, WTempFile)
              rt1Id == RootLookup(inTbl, dId, RTempFile)
              rt2Id == RootLookup(inTbl, dId, RTempFile2)
              fId   == RootLookup(inTbl, dId, ForeignFile)
          IN /\ fId = 0
             /\ IsRegularFile(inTbl, mId)
             /\ \/ \* Case 1: normal sealed entry (with optional valid removing .write-* prefix)
                   /\ inTbl[mId].content = "sealed:h0"
                   /\ IsRegularFile(inTbl, gId) /\ inTbl[gId].content = "h0"
                   /\ ValidTempForExpected(inTbl, wtId, "removing:h0", FALSE)
                   /\ ValidTempForExpected(inTbl, rt1Id, "removing:h0", FALSE)
                   /\ ValidTempForExpected(inTbl, rt2Id, "removing:h0", FALSE)
                \/ \* Case 2: on-disk Removing=TRUE entry (sealed or aborted), missing gen allowed;
                   \* for sealed removing:h0, a leftover complete sealed:h0 .write-* from Seal crash
                   \* before RemoverRemoveTemp is also valid!
                   /\ inTbl[mId].content \in {"removing:h0", "abort_removing:h0"}
                   /\ (gId = 0 \/ (IsRegularFile(inTbl, gId) /\ inTbl[gId].content = "h0"))
                   /\ ValidTempForExpected(inTbl, wtId, inTbl[mId].content, inTbl[mId].content = "removing:h0")
                   /\ ValidTempForExpected(inTbl, rt1Id, inTbl[mId].content, FALSE)
                   /\ ValidTempForExpected(inTbl, rt2Id, inTbl[mId].content, FALSE)
                \/ \* Case 3: unsealed marker + complete abort_removing:h0 temp (pre-rename Abort crash); gen must still exist
                   /\ inTbl[mId].content = "unsealed"
                   /\ IsRegularFile(inTbl, wtId) /\ inTbl[wtId].content = "abort_removing:h0"
                   /\ IsRegularFile(inTbl, gId) /\ inTbl[gId].content = "h0"
                   /\ ValidTempForExpected(inTbl, rt1Id, "abort_removing:h0", FALSE)
                   /\ ValidTempForExpected(inTbl, rt2Id, "abort_removing:h0", FALSE)
                \/ \* Case 4: unsealed marker + complete sealed:h0 temp (pre-rename Seal crash); gen must still exist
                   /\ inTbl[mId].content = "unsealed"
                   /\ IsRegularFile(inTbl, wtId) /\ inTbl[wtId].content = "sealed:h0"
                   /\ IsRegularFile(inTbl, gId) /\ inTbl[gId].content = "h0"
                   /\ ValidTempForExpected(inTbl, rt1Id, "removing:h0", TRUE)
                   /\ ValidTempForExpected(inTbl, rt2Id, "removing:h0", TRUE)

DirExistsAndUnrecoverable(inTbl) ==
    (RootLookup(inTbl, BaseDirInode, EntryName) # 0) /\ ~InspectWouldAccept(inTbl)

-----------------------------------------------------------------------------
\* Writer Actions: Staged Create -> WriteGen -> Split Seal OR Split Abort

\* Step C1: Create private staging directory .creating-1 (NOT chart-1!)
WriterCreateStage ==
    /\ wPC = "Idle"
    /\ nextInode <= MaxInodeId
    /\ RootLookup(inodes, BaseDirInode, StageDirName) = 0
    /\ LET dirId  == nextInode
           newDir == [kind |-> KindDir, owned |-> TRUE, content |-> "creating",
                      dirMap |-> EmptyDirContent, alive |-> TRUE]
       IN /\ inodes' = [inodes EXCEPT
                            ![BaseDirInode].dirMap[StageDirName] = dirId,
                            ![dirId] = newDir]
          /\ nextInode' = nextInode + 1
          /\ wPC'       = "CreatingDir"
          /\ wDirInode' = dirId
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Step C2: Write unsealed cache-manifest.json inside .creating-1 (with final Directory & DirectoryIdentity)
WriterWriteStageMarker ==
    /\ wPC = "CreatingDir"
    /\ nextInode <= MaxInodeId
    /\ IF RootLookup(inodes, BaseDirInode, StageDirName) # wDirInode
          \/ RootLookup(inodes, wDirInode, MarkerFile) # 0
       THEN
           /\ wPC' = "Failed"
           /\ UNCHANGED <<inodes, nextInode, wMarkerInode, wMarkerHash>>
       ELSE
           LET mId  == nextInode
               newM == [kind |-> KindFile, owned |-> TRUE, content |-> "unsealed",
                        dirMap |-> EmptyDirContent, alive |-> TRUE]
           IN /\ inodes' = [inodes EXCEPT
                                ![wDirInode].dirMap[MarkerFile] = mId,
                                ![mId] = newM]
              /\ nextInode'    = nextInode + 1
              /\ wPC'          = "CreatingMarker"
              /\ wMarkerInode' = mId
              /\ wMarkerHash'  = "unsealed"
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Step C3: Atomically Rename .creating-1 -> chart-1 (only if chart-1 does not exist)
WriterPublishDir ==
    /\ wPC = "CreatingMarker"
    /\ LET curStage == RootLookup(inodes, BaseDirInode, StageDirName)
           curEntry == RootLookup(inodes, BaseDirInode, EntryName)
           curM     == RootLookup(inodes, wDirInode, MarkerFile)
           ok       == curStage = wDirInode /\ curEntry = 0
                       /\ curM = wMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = "unsealed"
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED inodes
          ELSE
              /\ inodes' = [inodes EXCEPT
                                ![BaseDirInode].dirMap[EntryName]    = wDirInode,
                                ![BaseDirInode].dirMap[StageDirName] = 0,
                                ![wDirInode].content                 = "chart"]
              /\ wPC'    = "Created"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Crash during Create() staging (before atomic rename to chart-1; EntryName is never published!)
WriterCreateCrash ==
    /\ ~crashUsed
    /\ wPC \in {"CreatingDir", "CreatingMarker"}
    /\ crashUsed' = TRUE
    /\ wPC'       = "Failed"
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

WriterWriteGen ==
    /\ wPC = "Created"
    /\ nextInode <= MaxInodeId
    /\ IF RootLookup(inodes, BaseDirInode, EntryName) # wDirInode
          \/ RootLookup(inodes, wDirInode, GenName) # 0
       THEN
           /\ wPC' = "Failed"
           /\ UNCHANGED <<inodes, nextInode, wGenInode, wGenHash>>
       ELSE
           LET gId == nextInode
               newG == [kind |-> KindFile, owned |-> TRUE, content |-> "h0",
                        dirMap |-> EmptyDirContent, alive |-> TRUE]
           IN /\ inodes' = [inodes EXCEPT
                                ![wDirInode].dirMap[GenName] = gId,
                                ![gId] = newG]
              /\ nextInode' = nextInode + 1
              /\ wPC'       = "WroteGen"
              /\ wGenInode' = gId
              /\ wGenHash'  = "h0"
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wDirInode, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Split Store.Seal(): Step S1 create .write-w with empty/partial/complete sealed:h0 manifest
WriterSealCreateTemp(tContent) ==
    /\ wPC = "WroteGen"
    /\ tContent \in {"tmp:empty", "tmp:partial", "sealed:h0"}
    /\ nextInode <= MaxInodeId
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curGen == RootLookup(inodes, wDirInode, GenName)
           curM   == RootLookup(inodes, wDirInode, MarkerFile)
           ok     == /\ curDir = wDirInode
                     /\ curGen = wGenInode /\ IsRegularFile(inodes, curGen) /\ inodes[curGen].content = wGenHash
                     /\ curM = wMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = wMarkerHash
                     /\ RootLookup(inodes, wDirInode, WTempFile) = 0
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED <<inodes, nextInode, wTempInode>>
          ELSE
              LET tId  == nextInode
                  newT == [kind |-> KindFile, owned |-> TRUE, content |-> tContent,
                           dirMap |-> EmptyDirContent, alive |-> TRUE]
              IN /\ inodes' = [inodes EXCEPT
                                   ![wDirInode].dirMap[WTempFile] = tId,
                                   ![tId] = newT]
                 /\ nextInode'  = nextInode + 1
                 /\ wTempInode' = tId
                 /\ wPC'        = "SealTemp"
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Step S1b: Finish writing partial/empty .write-w to complete "sealed:h0"
WriterSealFinishTemp ==
    /\ wPC = "SealTemp"
    /\ inodes[wTempInode].content \in {"tmp:empty", "tmp:partial"}
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curT   == RootLookup(inodes, wDirInode, WTempFile)
           ok     == curDir = wDirInode /\ curT = wTempInode /\ IsRegularFile(inodes, curT)
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED inodes
          ELSE
              /\ inodes' = [inodes EXCEPT ![wTempInode].content = "sealed:h0"]
              /\ UNCHANGED wPC
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Step S2: Atomically Rename .write-w ("sealed:h0") -> cache-manifest.json
WriterSealRenameTemp ==
    /\ wPC = "SealTemp"
    /\ inodes[wTempInode].content = "sealed:h0"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curM   == RootLookup(inodes, wDirInode, MarkerFile)
           curT   == RootLookup(inodes, wDirInode, WTempFile)
           ok     == /\ curDir = wDirInode
                     /\ curM = wMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = wMarkerHash
                     /\ curT = wTempInode /\ IsRegularFile(inodes, curT) /\ inodes[curT].content = "sealed:h0"
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED <<inodes, wMarkerInode, wMarkerHash, wTempInode>>
          ELSE
              /\ inodes' = [inodes EXCEPT
                                ![wDirInode].dirMap[MarkerFile] = wTempInode,
                                ![wDirInode].dirMap[WTempFile]  = 0]
              /\ wMarkerInode' = wTempInode
              /\ wMarkerHash'  = "sealed:h0"
              /\ wTempInode'   = 0
              /\ wPC'          = "Sealed"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Crash during Store.Seal() before Rename:
\* - Complete "sealed:h0" .write-w MUST be recoverable by inspect()/Remove() (checked in orphanedCorrupt!)
\* - Empty/partial .write-w over unsealed marker fails closed (tracked honestly in partialUnsealedTempCrash).
WriterSealCrash ==
    /\ ~crashUsed
    /\ wPC = "SealTemp"
    /\ LET isPartial == inodes[wTempInode].content \in {"tmp:empty", "tmp:partial"}
       IN /\ crashUsed'                = TRUE
          /\ wPC'                      = "Failed"
          /\ partialUnsealedTempCrash' = (partialUnsealedTempCrash \/ isPartial)
          /\ orphanedCorrupt'          = (orphanedCorrupt \/ (~isPartial /\ ~tampered /\ rPC \notin {"RemovedMarker", "CheckedEmpty"} /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, emptyDirAfterMarkerCrash>>

\* Split Store.Abort(): Step A1 create .write-w with empty/partial/complete abort_removing:h0 manifest
WriterAbortCreateTemp(tContent) ==
    /\ wPC = "WroteGen"
    /\ tContent \in {"tmp:empty", "tmp:partial", "abort_removing:h0"}
    /\ nextInode <= MaxInodeId
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curM   == RootLookup(inodes, wDirInode, MarkerFile)
           ok     == /\ curDir = wDirInode
                     /\ curM = wMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = wMarkerHash
                     /\ RootLookup(inodes, wDirInode, WTempFile) = 0
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED <<inodes, nextInode, wTempInode>>
          ELSE
              LET tId  == nextInode
                  newT == [kind |-> KindFile, owned |-> TRUE, content |-> tContent,
                           dirMap |-> EmptyDirContent, alive |-> TRUE]
              IN /\ inodes' = [inodes EXCEPT
                                   ![wDirInode].dirMap[WTempFile] = tId,
                                   ![tId] = newT]
                 /\ nextInode'  = nextInode + 1
                 /\ wTempInode' = tId
                 /\ wPC'        = "AbortTemp"
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

WriterAbortFinishTemp ==
    /\ wPC = "AbortTemp"
    /\ inodes[wTempInode].content \in {"tmp:empty", "tmp:partial"}
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curT   == RootLookup(inodes, wDirInode, WTempFile)
           ok     == curDir = wDirInode /\ curT = wTempInode /\ IsRegularFile(inodes, curT)
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED inodes
          ELSE
              /\ inodes' = [inodes EXCEPT ![wTempInode].content = "abort_removing:h0"]
              /\ UNCHANGED wPC
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

WriterAbortRenameTemp ==
    /\ wPC = "AbortTemp"
    /\ inodes[wTempInode].content = "abort_removing:h0"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curM   == RootLookup(inodes, wDirInode, MarkerFile)
           curT   == RootLookup(inodes, wDirInode, WTempFile)
           ok     == curDir = wDirInode /\ curM = wMarkerInode /\ curT = wTempInode
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED <<inodes, wMarkerInode, wMarkerHash, wTempInode>>
          ELSE
              /\ inodes' = [inodes EXCEPT
                                ![wDirInode].dirMap[MarkerFile] = wTempInode,
                                ![wDirInode].dirMap[WTempFile]  = 0]
              /\ wMarkerInode' = wTempInode
              /\ wMarkerHash'  = "abort_removing:h0"
              /\ wTempInode'   = 0
              /\ wPC'          = "AbortMarked"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

WriterAbortRemoveGen ==
    /\ wPC = "AbortMarked"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curGen == RootLookup(inodes, wDirInode, GenName)
           ok     == curDir = wDirInode /\ curGen = wGenInode /\ IsRegularFile(inodes, curGen) /\ inodes[curGen].content = wGenHash
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED inodes
          ELSE
              /\ inodes' = [inodes EXCEPT ![wDirInode].dirMap[GenName] = 0]
              /\ wPC'    = "AbortRemovedGen"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

WriterAbortRemoveMarker ==
    /\ wPC = "AbortRemovedGen"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curM   == RootLookup(inodes, wDirInode, MarkerFile)
           onlyM  == DirEntryNames(inodes, wDirInode) = {MarkerFile}
           ok     == curDir = wDirInode /\ onlyM /\ curM = wMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = wMarkerHash
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED inodes
          ELSE
              /\ inodes' = [inodes EXCEPT ![wDirInode].dirMap[MarkerFile] = 0]
              /\ wPC'    = "AbortRemovedMarker"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

WriterAbortRemoveDir ==
    /\ wPC = "AbortRemovedMarker"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
       IN IF curDir # wDirInode \/ ~DirIsEmpty(inodes, wDirInode) THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED inodes
          ELSE
              /\ inodes' = [inodes EXCEPT ![BaseDirInode].dirMap[EntryName] = 0]
              /\ wPC'    = "Aborted"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Crash during Store.Abort():
\* - Complete abort_removing:h0 temp, AbortMarked, AbortRemovedGen -> MUST be recoverable (orphanedCorrupt check!)
\* - Partial/empty .write-w over unsealed marker -> fails closed (partialUnsealedTempCrash)
\* - After MarkerFile unlinked (AbortRemovedMarker) -> fails closed (emptyDirAfterMarkerCrash)
WriterAbortCrash ==
    /\ ~crashUsed
    /\ wPC \in {"AbortTemp", "AbortMarked", "AbortRemovedGen", "AbortRemovedMarker"}
    /\ LET isPartial == (wPC = "AbortTemp") /\ (inodes[wTempInode].content \in {"tmp:empty", "tmp:partial"})
           isPostM   == (wPC = "AbortRemovedMarker")
       IN /\ crashUsed'                = TRUE
          /\ wPC'                      = "Failed"
          /\ partialUnsealedTempCrash' = (partialUnsealedTempCrash \/ isPartial)
          /\ emptyDirAfterMarkerCrash' = (emptyDirAfterMarkerCrash \/ isPostM)
          /\ orphanedCorrupt'          = (orphanedCorrupt \/ (~isPartial /\ ~isPostM /\ ~tampered /\ rPC \notin {"RemovedMarker", "CheckedEmpty"} /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed>>

-----------------------------------------------------------------------------
\* Remover Actions (cache.go:793-1058)

RemoverInspect ==
    /\ rPC = "Idle"
    /\ LET dId == RootLookup(inodes, BaseDirInode, EntryName)
       IN IF ~IsPlainDir(inodes, dId) \/ ~InspectWouldAccept(inodes) THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed>>
          ELSE
              LET mId      == RootLookup(inodes, dId, MarkerFile)
                  gId      == RootLookup(inodes, dId, GenName)
                  wtId     == RootLookup(inodes, dId, WTempFile)
                  rt1Id    == RootLookup(inodes, dId, RTempFile)
                  rt2Id    == RootLookup(inodes, dId, RTempFile2)
                  tId      == IF wtId # 0 THEN wtId ELSE IF rt1Id # 0 THEN rt1Id ELSE rt2Id
                  mContent == inodes[mId].content
                  isRem    == mContent \in {"removing:h0", "abort_removing:h0"}
                  recSeal  == (mContent = "unsealed") /\ (wtId # 0) /\ (inodes[wtId].content = "sealed:h0")
                  nextAfterMark == IF tId # 0 THEN "MarkedRemoving"
                                   ELSE IF gId # 0 THEN "RemovedTemp"
                                   ELSE "RemovedGen"
              IN /\ rPC'            = IF isRem THEN nextAfterMark ELSE "Inspected"
                 /\ rDirInode'      = dId
                 /\ rGenInode'      = gId
                 /\ rGenHash'       = IF gId # 0 THEN "h0" ELSE "none"
                 /\ rTempInode'     = tId
                 /\ rTempHash'      = IF tId # 0 THEN inodes[tId].content ELSE "none"
                 /\ rMarkerInode'   = mId
                 /\ rMarkerHash'    = mContent
                 /\ rRecoverSealed' = recSeal
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverCreateWriteTemp(tContent) ==
    /\ rPC = "Inspected"
    /\ LET fullTag == IF rMarkerHash = "unsealed" /\ ~rRecoverSealed THEN "abort_removing:h0" ELSE "removing:h0"
       IN /\ tContent \in {"tmp:empty", "tmp:partial", fullTag}
          /\ nextInode <= MaxInodeId
          /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
                 curM   == RootLookup(inodes, rDirInode, MarkerFile)
                 slot   == IF RootLookup(inodes, rDirInode, RTempFile) = 0 THEN RTempFile
                           ELSE IF RootLookup(inodes, rDirInode, RTempFile2) = 0 THEN RTempFile2
                           ELSE "none"
                 ok     == curDir = rDirInode /\ curM = rMarkerInode /\ IsRegularFile(inodes, curM)
                           /\ inodes[curM].content = rMarkerHash /\ slot # "none"
             IN IF ~ok THEN
                    /\ rPC' = "Failed"
                    /\ UNCHANGED <<inodes, nextInode, rTempInode, rTempHash>>
                ELSE
                    LET tId  == nextInode
                        newT == [kind |-> KindFile, owned |-> TRUE, content |-> tContent,
                                 dirMap |-> EmptyDirContent, alive |-> TRUE]
                    IN /\ inodes' = [inodes EXCEPT
                                         ![rDirInode].dirMap[slot] = tId,
                                         ![tId] = newT]
                       /\ nextInode'  = nextInode + 1
                       /\ rTempInode' = tId
                       /\ rTempHash'  = tContent
                       /\ rPC'        = "CreatedWriteTemp"
    /\ UNCHANGED <<crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverCrashAfterWriteTemp ==
    /\ ~crashUsed
    /\ rPC = "CreatedWriteTemp"
    /\ crashUsed'       = TRUE
    /\ rPC'             = "Idle"
    /\ orphanedCorrupt' = (orphanedCorrupt \/ (~tampered /\ wPC # "AbortRemovedMarker" /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverFinishWriteTemp ==
    /\ rPC = "CreatedWriteTemp"
    /\ rTempHash \in {"tmp:empty", "tmp:partial"}
    /\ LET curDir  == RootLookup(inodes, BaseDirInode, EntryName)
           rt1Id   == RootLookup(inodes, rDirInode, RTempFile)
           rt2Id   == RootLookup(inodes, rDirInode, RTempFile2)
           curT    == IF rt1Id = rTempInode THEN rt1Id ELSE IF rt2Id = rTempInode THEN rt2Id ELSE 0
           fullTag == IF rMarkerHash = "unsealed" /\ ~rRecoverSealed THEN "abort_removing:h0" ELSE "removing:h0"
           ok      == curDir = rDirInode /\ curT = rTempInode /\ IsRegularFile(inodes, curT) /\ inodes[curT].content = rTempHash
       IN IF ~ok THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, rTempHash>>
          ELSE
              /\ inodes'    = [inodes EXCEPT ![rTempInode].content = fullTag]
              /\ rTempHash' = fullTag
              /\ UNCHANGED rPC
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverRenameWriteTemp ==
    /\ rPC = "CreatedWriteTemp"
    /\ rTempHash \in {"removing:h0", "abort_removing:h0"}
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curM   == RootLookup(inodes, rDirInode, MarkerFile)
           rt1Id  == RootLookup(inodes, rDirInode, RTempFile)
           rt2Id  == RootLookup(inodes, rDirInode, RTempFile2)
           slot   == IF rt1Id = rTempInode THEN RTempFile ELSE IF rt2Id = rTempInode THEN RTempFile2 ELSE "none"
           wtId   == RootLookup(inodes, rDirInode, WTempFile)
           ok     == curDir = rDirInode /\ curM = rMarkerInode /\ slot # "none"
                     /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = rMarkerHash
       IN IF ~ok THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, rMarkerInode, rMarkerHash, rTempInode, rTempHash>>
          ELSE
              LET remRt1 == IF slot = RTempFile THEN 0 ELSE rt1Id
                  remRt2 == IF slot = RTempFile2 THEN 0 ELSE rt2Id
                  nextT  == IF wtId # 0 THEN wtId ELSE IF remRt1 # 0 THEN remRt1 ELSE remRt2
              IN /\ inodes' = [inodes EXCEPT
                                   ![rDirInode].dirMap[MarkerFile] = rTempInode,
                                   ![rDirInode].dirMap[slot]       = 0]
                 /\ rMarkerInode' = rTempInode
                 /\ rMarkerHash'  = rTempHash
                 /\ rTempInode'   = nextT
                 /\ rTempHash'    = IF nextT # 0 THEN inodes[nextT].content ELSE "none"
                 /\ rPC'          = IF nextT # 0 THEN "MarkedRemoving"
                                    ELSE IF rGenInode # 0 THEN "RemovedTemp"
                                    ELSE "RemovedGen"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverVerifyTemp ==
    /\ rPC = "MarkedRemoving"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           wtId   == RootLookup(inodes, rDirInode, WTempFile)
           rt1Id  == RootLookup(inodes, rDirInode, RTempFile)
           rt2Id  == RootLookup(inodes, rDirInode, RTempFile2)
           curT   == IF wtId = rTempInode THEN wtId ELSE IF rt1Id = rTempInode THEN rt1Id ELSE IF rt2Id = rTempInode THEN rt2Id ELSE 0
           ok     == curDir = rDirInode /\ curT = rTempInode /\ IsRegularFile(inodes, curT) /\ inodes[curT].content = rTempHash
       IN rPC' = IF ok THEN "VerifiedTemp" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverRemoveTemp ==
    /\ rPC = "VerifiedTemp"
    /\ LET wtId   == RootLookup(inodes, rDirInode, WTempFile)
           rt1Id  == RootLookup(inodes, rDirInode, RTempFile)
           rt2Id  == RootLookup(inodes, rDirInode, RTempFile2)
           tName  == IF wtId = rTempInode THEN WTempFile ELSE IF rt1Id = rTempInode THEN RTempFile ELSE RTempFile2
           target == RootLookup(inodes, rDirInode, tName)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, rTempInode, rTempHash, posixUnlinkToctou>>
          ELSE
              LET remW  == IF tName = WTempFile THEN 0 ELSE wtId
                  remR1 == IF tName = RTempFile THEN 0 ELSE rt1Id
                  remR2 == IF tName = RTempFile2 THEN 0 ELSE rt2Id
                  nextT == IF remW # 0 THEN remW ELSE IF remR1 # 0 THEN remR1 ELSE remR2
              IN /\ inodes'            = [inodes EXCEPT ![rDirInode].dirMap[tName] = 0]
                 /\ posixUnlinkToctou' = (posixUnlinkToctou \/ ~inodes[target].owned)
                 /\ rTempInode'        = nextT
                 /\ rTempHash'         = IF nextT # 0 THEN inodes[nextT].content ELSE "none"
                 /\ rPC'               = IF nextT # 0 THEN "MarkedRemoving"
                                         ELSE IF rGenInode # 0 THEN "RemovedTemp"
                                         ELSE "RemovedGen"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverVerifyGen ==
    /\ rPC = "RemovedTemp"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curGen == RootLookup(inodes, rDirInode, GenName)
           ok     == curDir = rDirInode /\ curGen = rGenInode /\ IsRegularFile(inodes, curGen) /\ inodes[curGen].content = rGenHash
       IN rPC' = IF ok THEN "VerifiedGen" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverRemoveGen ==
    /\ rPC = "VerifiedGen"
    /\ LET target == RootLookup(inodes, rDirInode, GenName)
           mId    == RootLookup(inodes, rDirInode, MarkerFile)
           wtId   == RootLookup(inodes, rDirInode, WTempFile)
           isLiveUnsealed ==
               /\ mId # 0 /\ inodes[mId].content = "unsealed"
               /\ (wtId = 0 \/ inodes[wtId].content \notin {"abort_removing:h0", "sealed:h0"})
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed>>
          ELSE
              /\ inodes'                     = [inodes EXCEPT ![rDirInode].dirMap[GenName] = 0]
              /\ deletedUnownedBeforeVerify' = (deletedUnownedBeforeVerify \/ (~inodes[target].owned /\ target = rGenInode))
              /\ posixUnlinkToctou'          = (posixUnlinkToctou \/ (~inodes[target].owned /\ target # rGenInode))
              /\ deletedUnsealed'            = (deletedUnsealed \/ isLiveUnsealed)
              /\ rPC'                        = "RemovedGen"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   orphanedCorrupt, partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverCrashAfterGen ==
    /\ ~crashUsed
    /\ rPC = "RemovedGen"
    /\ crashUsed'       = TRUE
    /\ rPC'             = "Idle"
    /\ orphanedCorrupt' = (orphanedCorrupt \/ (~tampered /\ wPC # "AbortRemovedMarker" /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverVerifyMarker ==
    /\ rPC = "RemovedGen"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curM   == RootLookup(inodes, rDirInode, MarkerFile)
           onlyM  == DirEntryNames(inodes, rDirInode) = {MarkerFile}
           ok     == curDir = rDirInode /\ onlyM /\ curM = rMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = rMarkerHash
       IN rPC' = IF ok THEN "VerifiedMarker" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverRemoveMarker ==
    /\ rPC = "VerifiedMarker"
    /\ LET target == RootLookup(inodes, rDirInode, MarkerFile)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou>>
          ELSE
              /\ inodes'                     = [inodes EXCEPT ![rDirInode].dirMap[MarkerFile] = 0]
              /\ deletedUnownedBeforeVerify' = (deletedUnownedBeforeVerify \/ (~inodes[target].owned /\ target = rMarkerInode))
              /\ posixUnlinkToctou'          = (posixUnlinkToctou \/ (~inodes[target].owned /\ target # rMarkerInode))
              /\ rPC'                        = "RemovedMarker"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnsealed, orphanedCorrupt, partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

\* Honest 1-syscall POSIX boundary: crash after unlinking cache-manifest.json and before rmdir(chart-1).
\* Because inspect/List/Remove fail closed without manifest proof, the empty dir is NOT auto-deleted.
RemoverCrashAfterMarker ==
    /\ ~crashUsed
    /\ rPC = "RemovedMarker"
    /\ crashUsed'                = TRUE
    /\ rPC'                      = "Idle"
    /\ emptyDirAfterMarkerCrash' = TRUE
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash>>

RemoverCheckEmptyAndClose ==
    /\ rPC = "RemovedMarker"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
       IN rPC' = IF curDir = rDirInode /\ DirIsEmpty(inodes, rDirInode) THEN "CheckedEmpty" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

RemoverRemoveEntryDir ==
    /\ rPC = "CheckedEmpty"
    /\ LET target == RootLookup(inodes, BaseDirInode, EntryName)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou>>
          ELSE IF IsPlainDir(inodes, target) /\ ~DirIsEmpty(inodes, target) THEN
              \* Kernel rmdir atomically refuses non-empty directory (ENOTEMPTY)
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou>>
          ELSE
              /\ inodes'                     = [inodes EXCEPT ![BaseDirInode].dirMap[EntryName] = 0]
              /\ deletedUnownedBeforeVerify' = (deletedUnownedBeforeVerify \/ (~inodes[target].owned /\ target = rDirInode))
              /\ posixUnlinkToctou'          = (posixUnlinkToctou \/ (~inodes[target].owned /\ target # rDirInode))
              /\ rPC'                        = "Done"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnsealed, orphanedCorrupt, partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

-----------------------------------------------------------------------------
\* Adversary Actions (actively enabled via AllowSameUIDSwap = TRUE!)

\* External unowned empty chart-<32hex> directory created without manifest (Round 2 Defect 2!)
AdvCreateExternalEmptyDir ==
    /\ AllowSameUIDSwap
    /\ ~advUsed
    /\ nextInode <= MaxInodeId
    /\ RootLookup(inodes, BaseDirInode, EntryName) = 0
    /\ LET extId  == nextInode
           extDir == [kind |-> KindDir, owned |-> FALSE, content |-> "external",
                      dirMap |-> EmptyDirContent, alive |-> TRUE]
       IN /\ inodes' = [inodes EXCEPT
                            ![BaseDirInode].dirMap[EntryName] = extId,
                            ![extId] = extDir]
          /\ nextInode' = nextInode + 1
          /\ advUsed'   = TRUE
          /\ tampered'  = TRUE
    /\ UNCHANGED <<crashUsed, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

AdvSwapGenToUnowned ==
    /\ AllowSameUIDSwap
    /\ ~advUsed
    /\ LET dId == RootLookup(inodes, BaseDirInode, EntryName)
       IN /\ IsPlainDir(inodes, dId)
          /\ RootLookup(inodes, dId, GenName) # 0
          /\ inodes'   = [inodes EXCEPT ![dId].dirMap[GenName] = UserInode]
          /\ advUsed'  = TRUE
          /\ tampered' = TRUE
    /\ UNCHANGED <<nextInode, crashUsed, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

AdvSwapEntryDirToUnowned ==
    /\ AllowSameUIDSwap
    /\ ~advUsed
    /\ RootLookup(inodes, BaseDirInode, EntryName) # 0
    /\ inodes'   = [inodes EXCEPT ![BaseDirInode].dirMap[EntryName] = UserInode]
    /\ advUsed'  = TRUE
    /\ tampered' = TRUE
    /\ UNCHANGED <<nextInode, crashUsed, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

AdvDropForeignFile ==
    /\ AllowSameUIDSwap
    /\ ~advUsed
    /\ LET dId == RootLookup(inodes, BaseDirInode, EntryName)
       IN /\ IsPlainDir(inodes, dId)
          /\ RootLookup(inodes, dId, ForeignFile) = 0
          /\ inodes'   = [inodes EXCEPT ![dId].dirMap[ForeignFile] = UserInode]
          /\ advUsed'  = TRUE
          /\ tampered' = TRUE
    /\ UNCHANGED <<nextInode, crashUsed, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

AdvTamperMarker ==
    /\ ~advUsed
    /\ LET dId == RootLookup(inodes, BaseDirInode, EntryName)
           mId == RootLookup(inodes, dId, MarkerFile)
       IN /\ IsRegularFile(inodes, mId)
          /\ inodes'   = [inodes EXCEPT ![mId].content = "tampered"]
          /\ advUsed'  = TRUE
          /\ tampered' = TRUE
    /\ UNCHANGED <<nextInode, crashUsed, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rRecoverSealed,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt,
                   partialUnsealedTempCrash, emptyDirAfterMarkerCrash>>

DoneStutter ==
    /\ wPC \in {"Sealed", "Aborted", "Failed"}
    /\ rPC \in {"Done", "Failed"}
    /\ UNCHANGED vars

Next ==
    \/ WriterCreateStage
    \/ WriterWriteStageMarker
    \/ WriterPublishDir
    \/ WriterCreateCrash
    \/ WriterWriteGen
    \/ \E tc \in {"tmp:empty", "tmp:partial", "sealed:h0"} : WriterSealCreateTemp(tc)
    \/ WriterSealFinishTemp
    \/ WriterSealRenameTemp
    \/ WriterSealCrash
    \/ \E tc \in {"tmp:empty", "tmp:partial", "abort_removing:h0"} : WriterAbortCreateTemp(tc)
    \/ WriterAbortFinishTemp
    \/ WriterAbortRenameTemp
    \/ WriterAbortRemoveGen
    \/ WriterAbortRemoveMarker
    \/ WriterAbortRemoveDir
    \/ WriterAbortCrash
    \/ RemoverInspect
    \/ \E tc \in {"tmp:empty", "tmp:partial", "removing:h0", "abort_removing:h0"} : RemoverCreateWriteTemp(tc)
    \/ RemoverFinishWriteTemp
    \/ RemoverCrashAfterWriteTemp
    \/ RemoverRenameWriteTemp
    \/ RemoverVerifyTemp
    \/ RemoverRemoveTemp
    \/ RemoverVerifyGen
    \/ RemoverRemoveGen
    \/ RemoverCrashAfterGen
    \/ RemoverVerifyMarker
    \/ RemoverRemoveMarker
    \/ RemoverCrashAfterMarker
    \/ RemoverCheckEmptyAndClose
    \/ RemoverRemoveEntryDir
    \/ AdvCreateExternalEmptyDir
    \/ AdvSwapGenToUnowned
    \/ AdvSwapEntryDirToUnowned
    \/ AdvDropForeignFile
    \/ AdvTamperMarker
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* SAFETY INVARIANTS

ZeroUnownedDeletionBeforeVerify == ~deletedUnownedBeforeVerify

ZeroUnsealedDeletion ==
    /\ ~deletedUnsealed
    /\ (wPC \in {"CreatingDir", "CreatingMarker", "Created", "WroteGen"} =>
            rPC \notin {"Inspected", "CreatedWriteTemp", "MarkedRemoving", "VerifiedTemp", "RemovedTemp",
                        "VerifiedGen", "RemovedGen", "VerifiedMarker", "RemovedMarker", "CheckedEmpty", "Done"})

NoOrphanedCorruptEntry == ~orphanedCorrupt

=============================================================================
