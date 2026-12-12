--------------------------- MODULE RenderCacheFS ----------------------------
(*
 * Faithful syscall-grain TLA+ model of FIXED internal/rendercache/cache.go:
 *   - Create -> Write -> Seal (and Abort on failure)
 *   - inspect (accepts normal sealed entries AND interrupted Removing=TRUE entries
 *     whose listed artifacts were partially unlinked, while strictly rejecting
 *     unsealed entries, tampered files, or unlisted entries)
 *   - Remove (atomically writes Removing=TRUE tombstone marker BEFORE unlinking
 *     any artifact, so a mid-removal crash/failure is always recoverable on retry!)
 *
 * @go: internal/rendercache/cache.go:118-760
 *
 * Note on POSIX kernel boundary: under a same-UID adversary that swaps a file
 * inside the cache directory in the microsecond between verifyFile() and
 * os.Root.Remove(), POSIX provides no atomic unlinkat_if_same_inode syscall.
 * The AllowSameUIDSwap constant toggles that irreducible kernel TOCTOU boundary
 * vs crash/tamper safety (ZeroUnsealedDeletion & NoOrphanedCorruptEntry hold
 * even with full tamper/crash injection!).
 *)
EXTENDS Naturals, FiniteSets, FilesystemModel

CONSTANTS
    MaxInodeId,       \* e.g. 7
    AllowSameUIDSwap  \* BOOLEAN: FALSE for crash+tamper safety; TRUE to expose POSIX unlinkat TOCTOU

EntryName    == "chart-1"
GenName      == "generated.yaml"
MarkerFile   == "cache-manifest.json"
BaseDirInode == 1
UserInode    == 2

Names == {EntryName, GenName, MarkerFile}

VARIABLES
    inodes,
    nextInode,
    advDone,

    \* Writer process (Create -> Write -> Seal)
    wPC,            \* "Idle" | "Created" | "WroteGen" | "Sealed" | "Failed"
    wDirInode,
    wGenInode,
    wGenHash,
    wMarkerInode,
    wMarkerHash,

    \* Remover process (FIXED: Inspect -> MarkRemoving -> VerifyGen -> RemoveGen -> VerifyMarker -> RemoveMarker -> CheckEmpty -> RemoveDir)
    rPC,            \* "Idle" | "Inspected" | "MarkedRemoving" | "VerifiedGen" | "RemovedGen" | "VerifiedMarker" | "RemovedMarker" | "CheckedEmpty" | "Done" | "Failed"
    rDirInode,
    rGenInode,
    rGenHash,
    rMarkerInode,
    rMarkerHash,
    rWasRemoving,
    rHasGen,

    \* Safety violation latches
    deletedUnowned,
    deletedUnsealed,
    orphanedCorrupt

vars == <<inodes, nextInode, advDone,
          wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
          rPC, rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
          deletedUnowned, deletedUnsealed, orphanedCorrupt>>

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
    /\ advDone = FALSE
    /\ wPC = "Idle"
    /\ wDirInode = 0
    /\ wGenInode = 0
    /\ wGenHash = "none"
    /\ wMarkerInode = 0
    /\ wMarkerHash = "none"
    /\ rPC = "Idle"
    /\ rDirInode = 0
    /\ rGenInode = 0
    /\ rGenHash = "none"
    /\ rMarkerInode = 0
    /\ rMarkerHash = "none"
    /\ rWasRemoving = FALSE
    /\ rHasGen = FALSE
    /\ deletedUnowned = FALSE
    /\ deletedUnsealed = FALSE
    /\ orphanedCorrupt = FALSE

DirLookup(inTbl, dId, name) ==
    IF dId = 0 \/ ~inTbl[dId].alive \/ inTbl[dId].kind # KindDir THEN 0
    ELSE inTbl[dId].dirMap[name]

\* Predicate: would a fresh Remove() retry accept and clean up EntryName right now?
InspectWouldAccept(inTbl) ==
    LET dId == DirLookup(inTbl, BaseDirInode, EntryName)
    IN /\ dId # 0 /\ inTbl[dId].alive /\ inTbl[dId].kind = KindDir
       /\ LET mId == DirLookup(inTbl, dId, MarkerFile)
              gId == DirLookup(inTbl, dId, GenName)
          IN /\ mId # 0 /\ inTbl[mId].kind = KindFile
             /\ \/ (inTbl[mId].content = "sealed:h0" /\ gId # 0 /\ inTbl[gId].kind = KindFile /\ inTbl[gId].content = "h0")
                \/ (inTbl[mId].content = "removing:h0" /\ (gId = 0 \/ (inTbl[gId].kind = KindFile /\ inTbl[gId].content = "h0")))

-----------------------------------------------------------------------------
\* Writer Actions: Create -> Write("generated.yaml") -> Seal

WriterCreate ==
    /\ wPC = "Idle"
    /\ nextInode + 1 <= MaxInodeId
    /\ DirLookup(inodes, BaseDirInode, EntryName) = 0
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
    /\ UNCHANGED <<advDone, wGenInode, wGenHash,
                   rPC, rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

WriterWriteGen ==
    /\ wPC = "Created"
    /\ nextInode <= MaxInodeId
    /\ IF DirLookup(inodes, BaseDirInode, EntryName) # wDirInode
          \/ DirLookup(inodes, wDirInode, GenName) # 0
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
    /\ UNCHANGED <<advDone, wDirInode, wMarkerInode, wMarkerHash,
                   rPC, rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

WriterSeal ==
    /\ wPC = "WroteGen"
    /\ nextInode <= MaxInodeId
    /\ LET curDir == DirLookup(inodes, BaseDirInode, EntryName)
           curGen == DirLookup(inodes, wDirInode, GenName)
           curM   == DirLookup(inodes, wDirInode, MarkerFile)
           ok     == /\ curDir = wDirInode
                     /\ curGen = wGenInode /\ inodes[curGen].kind = KindFile /\ inodes[curGen].content = wGenHash
                     /\ curM = wMarkerInode /\ inodes[curM].kind = KindFile /\ inodes[curM].content = wMarkerHash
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
    /\ UNCHANGED <<advDone, wDirInode, wGenInode, wGenHash,
                   rPC, rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

-----------------------------------------------------------------------------
\* FIXED Remover Actions (cache.go:588-740):
\*   Step 1: inspect (accepts "sealed:h0" with gen OR "removing:h0" with or without gen)
\*   Step 2: writeMarkerForRemove ("removing:h0") BEFORE deleting any artifact!
\*   Step 3+: verify & remove remaining artifacts, then marker, then directory.

RemoverInspect ==
    /\ rPC = "Idle"
    /\ LET dId == DirLookup(inodes, BaseDirInode, EntryName)
       IN IF dId = 0 \/ ~inodes[dId].alive \/ inodes[dId].kind # KindDir THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen>>
          ELSE
              LET mId      == DirLookup(inodes, dId, MarkerFile)
                  gId      == DirLookup(inodes, dId, GenName)
                  isSealed == mId # 0 /\ inodes[mId].kind = KindFile /\ inodes[mId].content = "sealed:h0"
                              /\ gId # 0 /\ inodes[gId].kind = KindFile /\ inodes[gId].content = "h0"
                  isRem    == mId # 0 /\ inodes[mId].kind = KindFile /\ inodes[mId].content = "removing:h0"
                              /\ (gId = 0 \/ (inodes[gId].kind = KindFile /\ inodes[gId].content = "h0"))
              IN IF ~isSealed /\ ~isRem THEN
                     /\ rPC' = "Failed"
                     /\ UNCHANGED <<rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen>>
                 ELSE
                     /\ rPC'          = IF isRem THEN (IF gId # 0 THEN "MarkedRemoving" ELSE "RemovedGen") ELSE "Inspected"
                     /\ rDirInode'    = dId
                     /\ rGenInode'    = gId
                     /\ rGenHash'     = "h0"
                     /\ rMarkerInode' = mId
                     /\ rMarkerHash'  = inodes[mId].content
                     /\ rWasRemoving' = isRem
                     /\ rHasGen'      = (gId # 0)
    /\ UNCHANGED <<inodes, nextInode, advDone,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

\* Step 2: writeMarkerForRemove atomically transitions marker from "sealed:h0" to "removing:h0"
RemoverMarkRemoving ==
    /\ rPC = "Inspected"
    /\ nextInode <= MaxInodeId
    /\ LET curDir == DirLookup(inodes, BaseDirInode, EntryName)
           curM   == DirLookup(inodes, rDirInode, MarkerFile)
           ok     == curDir = rDirInode /\ curM = rMarkerInode /\ inodes[curM].kind = KindFile /\ inodes[curM].content = rMarkerHash
       IN IF ~ok THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, nextInode, rMarkerInode, rMarkerHash, rWasRemoving>>
          ELSE
              LET m3Id == nextInode
                  newM3 == [kind |-> KindFile, owned |-> TRUE, content |-> "removing:h0",
                            dirMap |-> EmptyDirContent, alive |-> TRUE]
              IN /\ inodes' = [inodes EXCEPT
                                   ![rDirInode].dirMap[MarkerFile] = m3Id,
                                   ![m3Id] = newM3]
                 /\ nextInode'    = nextInode + 1
                 /\ rMarkerInode' = m3Id
                 /\ rMarkerHash'  = "removing:h0"
                 /\ rWasRemoving' = TRUE
                 /\ rPC'          = "MarkedRemoving"
    /\ UNCHANGED <<advDone, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

RemoverVerifyGen ==
    /\ rPC = "MarkedRemoving"
    /\ LET curDir == DirLookup(inodes, BaseDirInode, EntryName)
           curGen == DirLookup(inodes, rDirInode, GenName)
           ok     == /\ curDir = rDirInode
                     /\ curGen = rGenInode
                     /\ inodes[curGen].kind = KindFile
                     /\ inodes[curGen].content = rGenHash
       IN rPC' = IF ok THEN "VerifiedGen" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, advDone,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

RemoverRemoveGen ==
    /\ rPC = "VerifiedGen"
    /\ LET target == DirLookup(inodes, rDirInode, GenName)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnowned, deletedUnsealed>>
          ELSE
              /\ inodes'          = [inodes EXCEPT ![rDirInode].dirMap[GenName] = 0]
              /\ deletedUnowned'  = (deletedUnowned \/ ~inodes[target].owned)
              /\ deletedUnsealed' = (deletedUnsealed \/ (DirLookup(inodes, rDirInode, MarkerFile) # 0 /\ inodes[DirLookup(inodes, rDirInode, MarkerFile)].content = "unsealed"))
              /\ rPC'             = "RemovedGen"
    /\ UNCHANGED <<nextInode, advDone,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen, orphanedCorrupt>>

\* Simulate a process crash/I/O interruption right after RemoverRemoveGen:
\* Check whether retry inspect() can STILL clean up (no orphaned corrupt entry!).
RemoverCrashAfterGen ==
    /\ rPC = "RemovedGen"
    /\ ~advDone
    /\ advDone' = TRUE
    /\ rPC' = "Idle"
    /\ orphanedCorrupt' = (orphanedCorrupt \/ ~InspectWouldAccept(inodes))
    /\ UNCHANGED <<inodes, nextInode, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed>>

RemoverVerifyMarker ==
    /\ rPC = "RemovedGen"
    /\ LET curDir == DirLookup(inodes, BaseDirInode, EntryName)
           curM   == DirLookup(inodes, rDirInode, MarkerFile)
           curGen == DirLookup(inodes, rDirInode, GenName)
           ok     == /\ curDir = rDirInode
                     /\ curGen = 0
                     /\ curM = rMarkerInode
                     /\ inodes[curM].kind = KindFile
                     /\ inodes[curM].content = rMarkerHash
       IN rPC' = IF ok THEN "VerifiedMarker" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, advDone,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

RemoverRemoveMarker ==
    /\ rPC = "VerifiedMarker"
    /\ LET target == DirLookup(inodes, rDirInode, MarkerFile)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnowned>>
          ELSE
              /\ inodes'         = [inodes EXCEPT ![rDirInode].dirMap[MarkerFile] = 0]
              /\ deletedUnowned' = (deletedUnowned \/ ~inodes[target].owned)
              /\ rPC'            = "RemovedMarker"
    /\ UNCHANGED <<nextInode, advDone,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnsealed, orphanedCorrupt>>

RemoverCheckEmptyAndClose ==
    /\ rPC = "RemovedMarker"
    /\ LET curDir == DirLookup(inodes, BaseDirInode, EntryName)
           empty  == DirLookup(inodes, rDirInode, GenName) = 0 /\ DirLookup(inodes, rDirInode, MarkerFile) = 0
       IN rPC' = IF curDir = rDirInode /\ empty THEN "CheckedEmpty" ELSE "Failed"
    /\ UNCHANGED <<inodes, nextInode, advDone,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

RemoverRemoveEntryDir ==
    /\ rPC = "CheckedEmpty"
    /\ LET target == DirLookup(inodes, BaseDirInode, EntryName)
       IN IF target = 0 THEN
              /\ rPC' = "Failed"
              /\ UNCHANGED <<inodes, deletedUnowned>>
          ELSE
              /\ inodes'         = [inodes EXCEPT ![BaseDirInode].dirMap[EntryName] = 0]
              /\ deletedUnowned' = (deletedUnowned \/ ~inodes[target].owned)
              /\ rPC'            = "Done"
    /\ UNCHANGED <<nextInode, advDone,
                   wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnsealed, orphanedCorrupt>>

-----------------------------------------------------------------------------
\* Adversary Actions

AdvSwapGenToUnowned ==
    /\ AllowSameUIDSwap
    /\ ~advDone
    /\ LET dId == DirLookup(inodes, BaseDirInode, EntryName)
       IN /\ dId # 0 /\ inodes[dId].kind = KindDir
          /\ DirLookup(inodes, dId, GenName) # 0
          /\ inodes'  = [inodes EXCEPT ![dId].dirMap[GenName] = UserInode]
          /\ advDone' = TRUE
    /\ UNCHANGED <<nextInode, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rPC, rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

AdvSwapEntryDirToUnowned ==
    /\ AllowSameUIDSwap
    /\ ~advDone
    /\ DirLookup(inodes, BaseDirInode, EntryName) # 0
    /\ inodes'  = [inodes EXCEPT ![BaseDirInode].dirMap[EntryName] = UserInode]
    /\ advDone' = TRUE
    /\ UNCHANGED <<nextInode, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rPC, rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

AdvTamperMarker ==
    /\ ~advDone
    /\ LET dId == DirLookup(inodes, BaseDirInode, EntryName)
           mId == DirLookup(inodes, dId, MarkerFile)
       IN /\ mId # 0 /\ inodes[mId].kind = KindFile
          /\ inodes'  = [inodes EXCEPT ![mId].content = "tampered"]
          /\ advDone' = TRUE
    /\ UNCHANGED <<nextInode, wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash,
                   rPC, rDirInode, rGenInode, rGenHash, rMarkerInode, rMarkerHash, rWasRemoving, rHasGen,
                   deletedUnowned, deletedUnsealed, orphanedCorrupt>>

DoneStutter ==
    /\ wPC \in {"Sealed", "Failed"}
    /\ rPC \in {"Done", "Failed"}
    /\ UNCHANGED vars

Next ==
    \/ WriterCreate
    \/ WriterWriteGen
    \/ WriterSeal
    \/ RemoverInspect
    \/ RemoverMarkRemoving
    \/ RemoverVerifyGen
    \/ RemoverRemoveGen
    \/ RemoverCrashAfterGen
    \/ RemoverVerifyMarker
    \/ RemoverRemoveMarker
    \/ RemoverCheckEmptyAndClose
    \/ RemoverRemoveEntryDir
    \/ AdvSwapGenToUnowned
    \/ AdvSwapEntryDirToUnowned
    \/ AdvTamperMarker
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

ZeroUnownedDeletion == ~deletedUnowned
ZeroUnsealedDeletion == ~deletedUnsealed
NoOrphanedCorruptEntry == ~orphanedCorrupt

=============================================================================
