--------------------------- MODULE RenderCacheFS ----------------------------
(*
 * Faithful syscall-grain TLA+ model of FIXED internal/rendercache/cache.go:
 *   - Create -> Write -> Seal, OR Abort (marks Removing=TRUE BEFORE unlinking)
 *   - inspect (accepts sealed entries, interrupted Removing=TRUE entries,
 *     valid .write-<nonce> crash remnants matching expected removing manifest
 *     prefix, and empty markerless chart-<nonce> directories; strictly rejects
 *     live unsealed entries, tampered files, or foreign/unowned files)
 *   - Remove (split writeMarkerForRemove into CreateWriteTemp + RenameWriteTemp
 *     with crash points after CreateWriteTemp, after RemoveGen, and after
 *     RemoveMarker!)
 *
 * @go: internal/rendercache/cache.go:227-890
 *
 * Honest POSIX kernel boundary under AllowSameUIDSwap = TRUE:
 *   - Any same-UID swap occurring BEFORE verifyFile / checkPlace is caught
 *     deterministically and refused (ZeroUnownedDeletionBeforeVerify).
 *   - POSIX unlinkat has no atomic unlink-if-same-inode syscall, so a same-UID
 *     swap strictly inside the verifyFile -> Remove kernel window is tracked
 *     honestly in posixUnlinkToctou rather than masked by disabling the attacker!
 *)
EXTENDS Naturals, FiniteSets, FilesystemModel

CONSTANTS
    MaxInodeId,       \* e.g. 9
    AllowSameUIDSwap  \* BOOLEAN: TRUE in CI to actively exercise swap adversary!

EntryName    == "chart-1"
GenName      == "generated.yaml"
MarkerFile   == "cache-manifest.json"
WTempFile    == ".write-w"
RTempFile    == ".write-r1"
RTempFile2   == ".write-r2"
ForeignFile  == "user.txt"
BaseDirInode == 1
UserInode    == 2

Names == {EntryName, GenName, MarkerFile, WTempFile, RTempFile, RTempFile2, ForeignFile}

VARIABLES
    inodes,
    nextInode,
    crashUsed,
    advUsed,
    tampered,

    \* Writer process (Create -> Write -> Seal OR Abort)
    wPC,            \* "Idle" | "Created" | "WroteGen" | "Sealed" | "AbortTemp" | "AbortMarked" | "AbortRemovedGen" | "AbortRemovedMarker" | "Aborted" | "Failed"
    wDirInode,
    wGenInode,
    wGenHash,
    wMarkerInode,
    wMarkerHash,
    wTempInode,

    \* Remover process (Inspect -> CreateWriteTemp -> RenameWriteTemp -> VerifyTemp -> RemoveTemp -> VerifyGen -> RemoveGen -> VerifyMarker -> RemoveMarker -> CheckEmpty -> RemoveDir)
    rPC,
    rDirInode,
    rGenInode,
    rGenHash,
    rTempInode,
    rTempHash,
    rMarkerInode,
    rMarkerHash,
    rEmptyMode,

    \* Safety violation & boundary latches
    deletedUnownedBeforeVerify,
    posixUnlinkToctou,
    deletedUnsealed,
    orphanedCorrupt

vars == <<inodes, nextInode, crashUsed, advUsed, tampered,
          wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
          rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
          deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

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
    /\ rEmptyMode = FALSE
    /\ deletedUnownedBeforeVerify = FALSE
    /\ posixUnlinkToctou = FALSE
    /\ deletedUnsealed = FALSE
    /\ orphanedCorrupt = FALSE

ValidTempForMarker(inTbl, tId, mContent) ==
    \/ tId = 0
    \/ /\ IsRegularFile(inTbl, tId)
       /\ \/ (mContent \in {"sealed:h0", "removing:h0"} /\ inTbl[tId].content \in {"tmp:empty", "tmp:partial", "removing:h0"})
          \/ (mContent = "abort_removing:h0" /\ inTbl[tId].content \in {"tmp:empty", "tmp:partial", "abort_removing:h0"})
          \/ (mContent = "unsealed" /\ inTbl[tId].content \in {"tmp:empty", "tmp:partial", "abort_removing:h0"})

\* Predicate: would a fresh inspect() + Remove() accept and clean up EntryName right now?
\* Matches fixed internal/rendercache/cache.go:inspect()!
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
             /\ \/ \* Case 1: empty markerless chart-<nonce> directory (Defect 3c recovery)
                   (mId = 0 /\ gId = 0 /\ wtId = 0 /\ rt1Id = 0 /\ rt2Id = 0)
                \/ \* Case 2: normal sealed entry (with optional valid removing .write-<nonce> prefix, Defect 3a)
                   /\ IsRegularFile(inTbl, mId)
                   /\ inTbl[mId].content = "sealed:h0"
                   /\ IsRegularFile(inTbl, gId) /\ inTbl[gId].content = "h0"
                   /\ ValidTempForMarker(inTbl, wtId, "sealed:h0")
                   /\ ValidTempForMarker(inTbl, rt1Id, "sealed:h0")
                   /\ ValidTempForMarker(inTbl, rt2Id, "sealed:h0")
                \/ \* Case 3: Removing=TRUE entry (sealed or aborted unsealed, Defect 3b), missing gen allowed
                   /\ IsRegularFile(inTbl, mId)
                   /\ inTbl[mId].content \in {"removing:h0", "abort_removing:h0"}
                   /\ (gId = 0 \/ (IsRegularFile(inTbl, gId) /\ inTbl[gId].content = "h0"))
                   /\ ValidTempForMarker(inTbl, wtId, inTbl[mId].content)
                   /\ ValidTempForMarker(inTbl, rt1Id, inTbl[mId].content)
                   /\ ValidTempForMarker(inTbl, rt2Id, inTbl[mId].content)
                \/ \* Case 4: Unsealed marker with complete abort_removing:h0 temp file (pre-rename Abort crash)
                   /\ IsRegularFile(inTbl, mId)
                   /\ inTbl[mId].content = "unsealed"
                   /\ IsRegularFile(inTbl, wtId) /\ inTbl[wtId].content = "abort_removing:h0"
                   /\ ValidTempForMarker(inTbl, rt1Id, "unsealed")
                   /\ ValidTempForMarker(inTbl, rt2Id, "unsealed")
                   /\ (gId = 0 \/ (IsRegularFile(inTbl, gId) /\ inTbl[gId].content = "h0"))

-----------------------------------------------------------------------------
DirExistsAndUnrecoverable(inTbl) ==
    (RootLookup(inTbl, BaseDirInode, EntryName) # 0) /\ ~InspectWouldAccept(inTbl)

\* Writer Actions: Create -> Write("generated.yaml") -> Seal OR Abort

WriterCreate ==
    /\ wPC = "Idle"
    /\ nextInode + 1 <= MaxInodeId
    /\ RootLookup(inodes, BaseDirInode, EntryName) = 0
    /\ LET dirId == nextInode
           mId   == nextInode + 1
           newDir == [kind |-> KindDir, owned |-> TRUE, content |-> "chart",
                      dirMap |-> [EmptyDirContent EXCEPT ![MarkerFile] = mId], alive |-> TRUE]
           newM   == [kind |-> KindFile, owned |-> TRUE, content |-> "unsealed",
                      dirMap |-> EmptyDirContent, alive |-> TRUE]
       IN /\ inodes' = [inodes EXCEPT
                            ![BaseDirInode].dirMap[EntryName] = dirId,
                            ![dirId] = newDir,
                            ![mId]   = newM]
          /\ nextInode'    = nextInode + 2
          /\ wPC'          = "Created"
          /\ wDirInode'    = dirId
          /\ wMarkerInode' = mId
          /\ wMarkerHash'  = "unsealed"
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wGenInode, wGenHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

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
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

WriterSeal ==
    /\ wPC = "WroteGen"
    /\ nextInode <= MaxInodeId
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curGen == RootLookup(inodes, wDirInode, GenName)
           curM   == RootLookup(inodes, wDirInode, MarkerFile)
           ok     == /\ curDir = wDirInode
                     /\ curGen = wGenInode /\ IsRegularFile(inodes, curGen) /\ inodes[curGen].content = wGenHash
                     /\ curM = wMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = wMarkerHash
       IN IF ~ok THEN
              /\ wPC' = "Failed"
              /\ UNCHANGED <<inodes, nextInode, wMarkerInode, wMarkerHash>>
          ELSE
              LET m2Id == nextInode
                  newM2 == [kind |-> KindFile, owned |-> TRUE, content |-> "sealed:h0",
                            dirMap |-> EmptyDirContent, alive |-> TRUE]
              IN /\ inodes' = [inodes EXCEPT
                                   ![wDirInode].dirMap[MarkerFile] = m2Id,
                                   ![m2Id] = newM2]
                 /\ nextInode'    = nextInode + 1
                 /\ wPC'          = "Sealed"
                 /\ wMarkerInode' = m2Id
                 /\ wMarkerHash'  = "sealed:h0"
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* FIXED Store.Abort() (Defect 3b):
\*   Step A1: Create .write-1 with Removing=TRUE manifest ("abort_removing:h0") BEFORE unlinking!
WriterAbortCreateTemp ==
    /\ wPC = "WroteGen"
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
              LET tId == nextInode
                  newT == [kind |-> KindFile, owned |-> TRUE, content |-> "abort_removing:h0",
                           dirMap |-> EmptyDirContent, alive |-> TRUE]
              IN /\ inodes' = [inodes EXCEPT
                                   ![wDirInode].dirMap[WTempFile] = tId,
                                   ![tId] = newT]
                 /\ nextInode'  = nextInode + 1
                 /\ wTempInode' = tId
                 /\ wPC'        = "AbortTemp"
    /\ UNCHANGED <<crashUsed, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Step A2: Rename .write-1 -> MarkerFile ("abort_removing:h0")
WriterAbortRenameTemp ==
    /\ wPC = "AbortTemp"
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
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Step A3: Unlink generated.yaml during Store.Abort()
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
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Step A4: Unlink MarkerFile during Store.Abort() (checks exactNames(nil) BEFORE unlinking marker!)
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
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Step A5: Remove empty entry directory during Store.Abort()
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
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Crash at any point during Store.Abort() (before rename, after mark, after gen, or after marker!)
WriterAbortCrash ==
    /\ ~crashUsed
    /\ wPC \in {"AbortTemp", "AbortMarked", "AbortRemovedGen", "AbortRemovedMarker"}
    /\ crashUsed' = TRUE
    /\ wPC'       = "Failed"
    /\ orphanedCorrupt' = (orphanedCorrupt \/ (~tampered /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed>>

-----------------------------------------------------------------------------
\* FIXED Remover Actions (cache.go:630-890)

RemoverInspect ==
    /\ rPC = "Idle"
    /\ LET dId == RootLookup(inodes, BaseDirInode, EntryName)
       IN IF ~IsPlainDir(inodes, dId) THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode>>
          ELSE IF ~InspectWouldAccept(inodes) THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode>>
          ELSE
              LET mId   == RootLookup(inodes, dId, MarkerFile)
                  gId   == RootLookup(inodes, dId, GenName)
                  wtId  == RootLookup(inodes, dId, WTempFile)
                  rt1Id == RootLookup(inodes, dId, RTempFile)
                  rt2Id == RootLookup(inodes, dId, RTempFile2)
                  tId   == IF wtId # 0 THEN wtId ELSE IF rt1Id # 0 THEN rt1Id ELSE rt2Id
              IN IF mId = 0 THEN
                     \* Empty markerless directory recovery (Defect 3c)
                     /\ rPC'          = "CheckedEmpty"
                     /\ rDirInode'    = dId
                     /\ rGenInode'    = 0
                     /\ rGenHash'     = "none"
                     /\ rTempInode'   = 0
                     /\ rTempHash'    = "none"
                     /\ rMarkerInode' = 0
                     /\ rMarkerHash'  = "none"
                     /\ rEmptyMode'   = TRUE
                 ELSE
                     LET mContent  == inodes[mId].content
                         isRem     == mContent \in {"removing:h0", "abort_removing:h0"}
                         nextAfterMark == IF tId # 0 THEN "MarkedRemoving"
                                          ELSE IF gId # 0 THEN "RemovedTemp"
                                          ELSE "RemovedGen"
                     IN /\ rPC'          = IF isRem THEN nextAfterMark ELSE "Inspected"
                        /\ rDirInode'    = dId
                        /\ rGenInode'    = gId
                        /\ rGenHash'     = IF gId # 0 THEN "h0" ELSE "none"
                        /\ rTempInode'   = tId
                        /\ rTempHash'    = IF tId # 0 THEN inodes[tId].content ELSE "none"
                        /\ rMarkerInode' = mId
                        /\ rMarkerHash'  = mContent
                        /\ rEmptyMode'   = FALSE
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Step 2a (SPLIT writeMarkerForRemove): create fresh .write-r* (O_EXCL) with removing manifest prefix
RemoverCreateWriteTemp(tContent) ==
    /\ rPC = "Inspected"
    /\ LET fullTag == IF rMarkerHash = "unsealed" THEN "abort_removing:h0" ELSE "removing:h0"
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
                    LET tId == nextInode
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
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Crash between creating .write-r* and Rename (Defect 3a crash point!)
RemoverCrashAfterWriteTemp ==
    /\ ~crashUsed
    /\ rPC = "CreatedWriteTemp"
    /\ crashUsed'       = TRUE
    /\ rPC'             = "Idle"
    /\ orphanedCorrupt' = (orphanedCorrupt \/ (~tampered /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed>>

\* Step 2a2: Finish writing partial/empty .write-r* to full removing tag (if no crash occurred mid-write)
RemoverFinishWriteTemp ==
    /\ rPC = "CreatedWriteTemp"
    /\ rTempHash \in {"tmp:empty", "tmp:partial"}
    /\ LET curDir  == RootLookup(inodes, BaseDirInode, EntryName)
           rt1Id   == RootLookup(inodes, rDirInode, RTempFile)
           rt2Id   == RootLookup(inodes, rDirInode, RTempFile2)
           curT    == IF rt1Id = rTempInode THEN rt1Id ELSE IF rt2Id = rTempInode THEN rt2Id ELSE 0
           fullTag == IF rMarkerHash = "unsealed" THEN "abort_removing:h0" ELSE "removing:h0"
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
                   rDirInode, rGenInode, rGenHash, rTempInode, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Step 2b (SPLIT writeMarkerForRemove): Rename .write-r* -> MarkerFile (only once full removing tag written)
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
                   rDirInode, rGenInode, rGenHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

\* Step 3 (if leftover .write-w or .write-r* temp file existed from earlier crash): verify & remove temp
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
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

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
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, deletedUnsealed, orphanedCorrupt>>

RemoverVerifyGen ==
    /\ rPC = "RemovedTemp"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curGen == RootLookup(inodes, rDirInode, GenName)
           ok     == curDir = rDirInode /\ curGen = rGenInode /\ IsRegularFile(inodes, curGen) /\ inodes[curGen].content = rGenHash
       IN rPC' = IF ok THEN "VerifiedGen" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

RemoverRemoveGen ==
    /\ rPC = "VerifiedGen"
    /\ LET target == RootLookup(inodes, rDirInode, GenName)
           mId    == RootLookup(inodes, rDirInode, MarkerFile)
           isLiveUnsealed == mId # 0 /\ inodes[mId].content = "unsealed" /\ RootLookup(inodes, rDirInode, WTempFile) = 0
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed>>
          ELSE
              /\ inodes'            = [inodes EXCEPT ![rDirInode].dirMap[GenName] = 0]
              /\ deletedUnownedBeforeVerify' = (deletedUnownedBeforeVerify \/ (~inodes[target].owned /\ target = rGenInode))
              /\ posixUnlinkToctou' = (posixUnlinkToctou \/ (~inodes[target].owned /\ target # rGenInode))
              /\ deletedUnsealed'   = (deletedUnsealed \/ isLiveUnsealed)
              /\ rPC'               = "RemovedGen"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode, orphanedCorrupt>>

RemoverCrashAfterGen ==
    /\ ~crashUsed
    /\ rPC = "RemovedGen"
    /\ crashUsed'       = TRUE
    /\ rPC'             = "Idle"
    /\ orphanedCorrupt' = (orphanedCorrupt \/ (~tampered /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed>>

RemoverVerifyMarker ==
    /\ rPC = "RemovedGen"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
           curM   == RootLookup(inodes, rDirInode, MarkerFile)
           onlyM  == DirEntryNames(inodes, rDirInode) = {MarkerFile}
           ok     == curDir = rDirInode /\ onlyM /\ curM = rMarkerInode /\ IsRegularFile(inodes, curM) /\ inodes[curM].content = rMarkerHash
       IN rPC' = IF ok THEN "VerifiedMarker" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

RemoverRemoveMarker ==
    /\ rPC = "VerifiedMarker"
    /\ LET target == RootLookup(inodes, rDirInode, MarkerFile)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou>>
          ELSE
              /\ inodes'            = [inodes EXCEPT ![rDirInode].dirMap[MarkerFile] = 0]
              /\ deletedUnownedBeforeVerify' = (deletedUnownedBeforeVerify \/ (~inodes[target].owned /\ target = rMarkerInode))
              /\ posixUnlinkToctou' = (posixUnlinkToctou \/ (~inodes[target].owned /\ target # rMarkerInode))
              /\ rPC'               = "RemovedMarker"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnsealed, orphanedCorrupt>>

\* Crash AFTER deleting cache-manifest.json and BEFORE removing empty entry dir (Defect 3c crash point!)
RemoverCrashAfterMarker ==
    /\ ~crashUsed
    /\ rPC = "RemovedMarker"
    /\ crashUsed'       = TRUE
    /\ rPC'             = "Idle"
    /\ orphanedCorrupt' = (orphanedCorrupt \/ (~tampered /\ DirExistsAndUnrecoverable(inodes)))
    /\ UNCHANGED <<inodes, nextInode, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed>>

RemoverCheckEmptyAndClose ==
    /\ rPC = "RemovedMarker"
    /\ LET curDir == RootLookup(inodes, BaseDirInode, EntryName)
       IN rPC' = IF curDir = rDirInode /\ DirIsEmpty(inodes, rDirInode) THEN "CheckedEmpty" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

RemoverRemoveEntryDir ==
    /\ rPC = "CheckedEmpty"
    /\ LET target == RootLookup(inodes, BaseDirInode, EntryName)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou>>
          ELSE IF IsPlainDir(inodes, target) /\ ~DirIsEmpty(inodes, target) THEN
              \* Kernel rmdir atomically refuses non-empty directory (ENOTEMPTY)!
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnownedBeforeVerify, posixUnlinkToctou>>
          ELSE
              /\ inodes'            = [inodes EXCEPT ![BaseDirInode].dirMap[EntryName] = 0]
              /\ deletedUnownedBeforeVerify' = (deletedUnownedBeforeVerify \/ (~inodes[target].owned /\ target = rDirInode))
              /\ posixUnlinkToctou' = (posixUnlinkToctou \/ (~inodes[target].owned /\ target # rDirInode))
              /\ rPC'               = "Done"
    /\ UNCHANGED <<nextInode, crashUsed, advUsed, tampered,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnsealed, orphanedCorrupt>>

-----------------------------------------------------------------------------
\* Adversary Actions (actively enabled via AllowSameUIDSwap = TRUE!)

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
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

AdvSwapEntryDirToUnowned ==
    /\ AllowSameUIDSwap
    /\ ~advUsed
    /\ RootLookup(inodes, BaseDirInode, EntryName) # 0
    /\ inodes'   = [inodes EXCEPT ![BaseDirInode].dirMap[EntryName] = UserInode]
    /\ advUsed'  = TRUE
    /\ tampered' = TRUE
    /\ UNCHANGED <<nextInode, crashUsed, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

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
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

AdvTamperMarker ==
    /\ ~advUsed
    /\ LET dId == RootLookup(inodes, BaseDirInode, EntryName)
           mId == RootLookup(inodes, dId, MarkerFile)
       IN /\ IsRegularFile(inodes, mId)
          /\ inodes'   = [inodes EXCEPT ![mId].content = "tampered"]
          /\ advUsed'  = TRUE
          /\ tampered' = TRUE
    /\ UNCHANGED <<nextInode, crashUsed, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
                   rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
                   deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

DoneStutter ==
    /\ wPC \in {"Sealed", "Aborted", "Failed"}
    /\ rPC \in {"Done", "Failed"}
    /\ UNCHANGED vars

Next ==
    \/ WriterCreate
    \/ WriterWriteGen
    \/ WriterSeal
    \/ WriterAbortCreateTemp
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
    \/ AdvSwapGenToUnowned
    \/ AdvSwapEntryDirToUnowned
    \/ AdvDropForeignFile
    \/ AdvTamperMarker
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

ZeroUnownedDeletionBeforeVerify == ~deletedUnownedBeforeVerify
ZeroUnsealedDeletion            == ~deletedUnsealed
NoOrphanedCorruptEntry          == ~orphanedCorrupt

=============================================================================
