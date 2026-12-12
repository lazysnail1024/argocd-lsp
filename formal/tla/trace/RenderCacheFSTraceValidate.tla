-------------------- MODULE RenderCacheFSTraceValidate ---------------------
(*
 * INSTANCE-bound NDJSON trace validation specification verifying real Go
 * `internal/rendercache` filesystem lifecycle and crash-recovery traces
 * directly against the authoritative `RenderCacheFS` behavioral specification.
 *
 * Enforces exact step-by-step parity on EVERY transition:
 *   - Every trace event executes the actual `RenderCacheFS` action (`RC!*`)
 *     via INSTANCE; illegal transitions deadlock immediately under TLC.
 *   - Every on-disk filesystem observation from real Go (`entryExists`,
 *     `markerState`, `genExists`, `tempCount`, `foreignExists`,
 *     `inspectAccepts`, `wPC`, `rPC`) MUST match the `RenderCacheFS` primed
 *     state (`TraceConformsInv`).
 *   - All `RenderCacheFS` safety invariants (`ZeroUnownedDeletionBeforeVerify`,
 *     `ZeroUnsealedDeletion`, `NoOrphanedCorruptEntry`) are re-verified at
 *     every trace state.
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets, Json, IOUtils, FilesystemModel

Trace  == ndJsonDeserialize(IOEnv.TRACE_PATH)
InitEv == Trace[1]

VARIABLES
    pc,
    mismatch,
    inodes,
    nextInode,
    crashUsed,
    advUsed,
    tampered,
    wPC,
    wDirInode,
    wGenInode,
    wGenHash,
    wMarkerInode,
    wMarkerHash,
    wTempInode,
    rPC,
    rDirInode,
    rGenInode,
    rGenHash,
    rTempInode,
    rTempHash,
    rMarkerInode,
    rMarkerHash,
    rEmptyMode,
    deletedUnownedBeforeVerify,
    posixUnlinkToctou,
    deletedUnsealed,
    orphanedCorrupt

rcVars == <<inodes, nextInode, crashUsed, advUsed, tampered,
            wPC, wDirInode, wGenInode, wGenHash, wMarkerInode, wMarkerHash, wTempInode,
            rPC, rDirInode, rGenInode, rGenHash, rTempInode, rTempHash, rMarkerInode, rMarkerHash, rEmptyMode,
            deletedUnownedBeforeVerify, posixUnlinkToctou, deletedUnsealed, orphanedCorrupt>>

vars == <<pc, mismatch, rcVars>>

RC == INSTANCE RenderCacheFS WITH
    MaxInodeId                 <- InitEv.maxInodeId,
    AllowSameUIDSwap           <- InitEv.allowSameUIDSwap,
    inodes                     <- inodes,
    nextInode                  <- nextInode,
    crashUsed                  <- crashUsed,
    advUsed                    <- advUsed,
    tampered                   <- tampered,
    wPC                        <- wPC,
    wDirInode                  <- wDirInode,
    wGenInode                  <- wGenInode,
    wGenHash                   <- wGenHash,
    wMarkerInode               <- wMarkerInode,
    wMarkerHash                <- wMarkerHash,
    wTempInode                 <- wTempInode,
    rPC                        <- rPC,
    rDirInode                  <- rDirInode,
    rGenInode                  <- rGenInode,
    rGenHash                   <- rGenHash,
    rTempInode                 <- rTempInode,
    rTempHash                  <- rTempHash,
    rMarkerInode               <- rMarkerInode,
    rMarkerHash                <- rMarkerHash,
    rEmptyMode                 <- rEmptyMode,
    deletedUnownedBeforeVerify <- deletedUnownedBeforeVerify,
    posixUnlinkToctou          <- posixUnlinkToctou,
    deletedUnsealed            <- deletedUnsealed,
    orphanedCorrupt            <- orphanedCorrupt

EntryExists(inTbl) ==
    RootLookup(inTbl, RC!BaseDirInode, RC!EntryName) # 0

MarkerTag(inTbl) ==
    LET dId == RootLookup(inTbl, RC!BaseDirInode, RC!EntryName)
    IN IF ~IsPlainDir(inTbl, dId) THEN "none"
       ELSE LET mId == RootLookup(inTbl, dId, RC!MarkerFile)
            IN IF mId = 0 THEN "none" ELSE inTbl[mId].content

GenExists(inTbl) ==
    LET dId == RootLookup(inTbl, RC!BaseDirInode, RC!EntryName)
    IN IsPlainDir(inTbl, dId) /\ (RootLookup(inTbl, dId, RC!GenName) # 0)

TempCount(inTbl) ==
    LET dId == RootLookup(inTbl, RC!BaseDirInode, RC!EntryName)
    IN IF ~IsPlainDir(inTbl, dId) THEN 0
       ELSE (IF RootLookup(inTbl, dId, RC!WTempFile) # 0 THEN 1 ELSE 0)
            + (IF RootLookup(inTbl, dId, RC!RTempFile) # 0 THEN 1 ELSE 0)
            + (IF RootLookup(inTbl, dId, RC!RTempFile2) # 0 THEN 1 ELSE 0)

ForeignExists(inTbl) ==
    LET dId == RootLookup(inTbl, RC!BaseDirInode, RC!EntryName)
    IN IsPlainDir(inTbl, dId) /\ (RootLookup(inTbl, dId, RC!ForeignFile) # 0)

PostMatch(ev) ==
    /\ ev.entryExists = EntryExists(inodes')
    /\ ev.markerState = MarkerTag(inodes')
    /\ ev.genExists = GenExists(inodes')
    /\ ev.tempCount = TempCount(inodes')
    /\ ev.foreignExists = ForeignExists(inodes')
    /\ ev.inspectAccepts = RC!InspectWouldAccept(inodes')
    /\ ev.wPC = wPC'
    /\ ev.rPC = rPC'

Init ==
    /\ pc = 1
    /\ mismatch = FALSE
    /\ RC!Init

Step ==
    /\ pc <= Len(Trace)
    /\ LET ev == Trace[pc]
           op == ev.op
       IN IF op = "init" THEN
              /\ pc' = pc + 1
              /\ UNCHANGED <<mismatch, rcVars>>
          ELSE IF op = "writerCreate" THEN
              /\ RC!WriterCreate
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerWriteGen" THEN
              /\ RC!WriterWriteGen
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerSeal" THEN
              /\ RC!WriterSeal
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerAbortCreateTemp" THEN
              /\ RC!WriterAbortCreateTemp
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerAbortRenameTemp" THEN
              /\ RC!WriterAbortRenameTemp
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerAbortRemoveGen" THEN
              /\ RC!WriterAbortRemoveGen
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerAbortRemoveMarker" THEN
              /\ RC!WriterAbortRemoveMarker
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerAbortRemoveDir" THEN
              /\ RC!WriterAbortRemoveDir
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "writerAbortCrash" THEN
              /\ RC!WriterAbortCrash
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerInspect" THEN
              /\ RC!RemoverInspect
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerCreateWriteTemp" THEN
              /\ RC!RemoverCreateWriteTemp(ev.tContent)
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerFinishWriteTemp" THEN
              /\ RC!RemoverFinishWriteTemp
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerCrashAfterWriteTemp" THEN
              /\ RC!RemoverCrashAfterWriteTemp
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerRenameWriteTemp" THEN
              /\ RC!RemoverRenameWriteTemp
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerVerifyTemp" THEN
              /\ RC!RemoverVerifyTemp
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerRemoveTemp" THEN
              /\ RC!RemoverRemoveTemp
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerVerifyGen" THEN
              /\ RC!RemoverVerifyGen
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerRemoveGen" THEN
              /\ RC!RemoverRemoveGen
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerCrashAfterGen" THEN
              /\ RC!RemoverCrashAfterGen
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerVerifyMarker" THEN
              /\ RC!RemoverVerifyMarker
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerRemoveMarker" THEN
              /\ RC!RemoverRemoveMarker
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerCrashAfterMarker" THEN
              /\ RC!RemoverCrashAfterMarker
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerCheckEmptyAndClose" THEN
              /\ RC!RemoverCheckEmptyAndClose
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "removerRemoveEntryDir" THEN
              /\ RC!RemoverRemoveEntryDir
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "advDropForeignFile" THEN
              /\ RC!AdvDropForeignFile
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE IF op = "advTamperMarker" THEN
              /\ RC!AdvTamperMarker
              /\ mismatch' = (mismatch \/ ~PostMatch(ev))
              /\ pc' = pc + 1
          ELSE
              /\ mismatch' = TRUE
              /\ pc' = pc + 1
              /\ UNCHANGED rcVars

Done == pc > Len(Trace) /\ UNCHANGED vars
Next == Step \/ Done
Spec == Init /\ [][Next]_vars

TraceConformsInv == ~mismatch

ModelInvariantsInv ==
    /\ RC!ZeroUnownedDeletionBeforeVerify
    /\ RC!ZeroUnsealedDeletion
    /\ RC!NoOrphanedCorruptEntry

=============================================================================
