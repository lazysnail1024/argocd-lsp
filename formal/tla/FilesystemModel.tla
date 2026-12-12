-------------------------- MODULE FilesystemModel --------------------------
(*
 * Foundation inode-graph filesystem model for TOCTOU and symlink-safety checks.
 *
 * Models Go 1.24+ os.Root handles (bound to directory inodes, not paths),
 * regular files, directories, symlinks, file content tags, directory maps,
 * Lstat vs OpenRoot vs f.Stat SameFile checks, atomic Rename, and Remove.
 *
 * Used by RenderCacheFS.tla.
 *)
EXTENDS Naturals, FiniteSets

\* Node kinds:
KindDir     == "Dir"
KindFile    == "File"
KindSymlink == "Symlink"

\* Inode record shape used by RenderCacheFS.tla:
\*   kind    : {"Dir", "File", "Symlink"}
\*   owned   : BOOLEAN (created by program vs external/unowned user file)
\*   content : Value (for KindFile: content tag; for KindDir: role tag)
\*   dirMap  : [EntryName -> InodeId \cup {0}] (for KindDir entries)
\*   alive   : BOOLEAN (still exists in inode table)

\* Check whether inode id is a plain directory (not symlink, not regular file).
IsPlainDir(inodes, id) ==
    /\ id # 0
    /\ inodes[id].alive
    /\ inodes[id].kind = KindDir

\* Check whether inode id is a regular file (not symlink, not directory).
IsRegularFile(inodes, id) ==
    /\ id # 0
    /\ inodes[id].alive
    /\ inodes[id].kind = KindFile

\* Directory lookup via an open *os.Root handle pinned to dirInode:
\* equivalent to parent.Lstat(name) returning the child inode id (0 if ENOENT).
RootLookup(inodes, dirInode, name) ==
    IF ~IsPlainDir(inodes, dirInode) THEN 0
    ELSE IF name \in DOMAIN inodes[dirInode].dirMap
         THEN inodes[dirInode].dirMap[name]
         ELSE 0

\* Check whether a directory inode has zero entries (for Remove(dir)).
DirIsEmpty(inodes, dirInode) ==
    /\ IsPlainDir(inodes, dirInode)
    /\ \A n \in DOMAIN inodes[dirInode].dirMap : inodes[dirInode].dirMap[n] = 0

\* Set of active entry names in a directory inode.
DirEntryNames(inodes, dirInode) ==
    IF ~IsPlainDir(inodes, dirInode) THEN {}
    ELSE {n \in DOMAIN inodes[dirInode].dirMap : inodes[dirInode].dirMap[n] # 0}

\* os.SameFile(a, b) is inode-identity equality (id # 0 /\ a = b).
SameFile(id1, id2) ==
    (id1 # 0) /\ (id1 = id2)

=============================================================================
