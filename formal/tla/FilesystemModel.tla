-------------------------- MODULE FilesystemModel --------------------------
(*
 * Foundation inode-graph filesystem model for TOCTOU and symlink-safety checks.
 *
 * Models Go 1.24+ os.Root handles (bound to directory inodes, not paths),
 * regular files, directories, symlinks, file content hashes, directory entries,
 * Lstat vs OpenRoot vs f.Stat SameFile checks, atomic Rename, and Remove.
 *
 * Used by RenderCacheFS.tla, RenderWorkflow.tla, and WorkspaceLoad.tla.
 *)
EXTENDS Naturals, FiniteSets

\* Node kinds:
KindDir     == "Dir"
KindFile    == "File"
KindSymlink == "Symlink"

\* Inode record:
\*   kind    : {"Dir", "File", "Symlink"}
\*   owned   : BOOLEAN (created by program vs external/unowned user file)
\*   content : Value (for KindFile: content tag; for KindDir: [EntryName -> InodeId \cup {0}]; for KindSymlink: target InodeId)
\*   mode    : {"0600", "0644", "0700", "0755", "other"}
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
    ELSE IF name \in DOMAIN inodes[dirInode].content
         THEN inodes[dirInode].content[name]
         ELSE 0

\* Check whether a directory inode has zero entries (for Remove(dir)).
DirIsEmpty(inodes, dirInode) ==
    /\ IsPlainDir(inodes, dirInode)
    /\ \A n \in DOMAIN inodes[dirInode].content : inodes[dirInode].content[n] = 0

\* Set of active entry names in a directory inode.
DirEntryNames(inodes, dirInode) ==
    IF ~IsPlainDir(inodes, dirInode) THEN {}
    ELSE {n \in DOMAIN inodes[dirInode].content : inodes[dirInode].content[n] # 0}

\* os.SameFile(a, b) is inode-identity equality (id # 0 /\ a = b).
SameFile(id1, id2) ==
    (id1 # 0) /\ (id1 = id2)

=============================================================================
