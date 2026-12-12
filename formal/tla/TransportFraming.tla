-------------------------- MODULE TransportFraming --------------------------
(*
 * Faithful TLA+ model of internal/lsp/transport.go (readHeaderLine + readMessage)
 * and internal/lsp/server.go (readLoop + exit code on EOF / exit before shutdown).
 *
 * @go: internal/lsp/transport.go:171-227 (chunked ReadSlice('\n') + bufio.ErrBufferFull
 *      reassembly up to 8192-byte header cap, duplicate/malformed header rejection,
 *      10 MiB body limit, and truncated/EOF handling)
 * @go: internal/lsp/server.go:219-283 (readLoop, exit/EOF exit code protocol)
 *)
EXTENDS Integers

CONSTANTS
    BufSize,        \* 4096 in Go bufio.NewReader; e.g. 2 in model
    MaxHeaderBytes, \* 8192 in Go (2 * BufSize); e.g. 4 in model
    MaxBodyBytes    \* 10 MiB in Go; e.g. 2 in model

VARIABLES
    \* Frame parser state
    fPC,            \* "Headers" | "LineChunking" | "Body" | "Parsed" | "FrameErr" | "EOF"
    headerBytes,    \* 0..MaxHeaderBytes (bytes committed across completed header lines)
    lineBytes,      \* 0..MaxHeaderBytes (bytes accumulated via ErrBufferFull for current line)
    hasLength,      \* BOOLEAN
    bodyLen,        \* -1..MaxBodyBytes+1

    \* Server shutdown/exit protocol state
    initialized,    \* BOOLEAN
    shutdown,       \* BOOLEAN
    exitCode        \* -1 (running) | 0 | 2

vars == <<fPC, headerBytes, lineBytes, hasLength, bodyLen, initialized, shutdown, exitCode>>

Init ==
    /\ fPC = "Headers"
    /\ headerBytes = 0
    /\ lineBytes = 0
    /\ hasLength = FALSE
    /\ bodyLen = -1
    /\ initialized = FALSE
    /\ shutdown = FALSE
    /\ exitCode = -1

\* readHeaderLine (transport.go:174-187): ReadSlice('\n') fills BufSize without '\n' (bufio.ErrBufferFull).
\* Fails with "LSP headers too large" whenever lineBytes + BufSize >= remaining (since '\n' is still missing!).
ReadLineChunkErrBufferFull ==
    /\ exitCode = -1
    /\ fPC \in {"Headers", "LineChunking"}
    /\ LET remaining == MaxHeaderBytes - headerBytes
       IN IF lineBytes + BufSize >= remaining THEN
              /\ fPC'       = "FrameErr"
              /\ lineBytes' = 0
          ELSE
              /\ fPC'       = "LineChunking"
              /\ lineBytes' = lineBytes + BufSize
    /\ UNCHANGED <<headerBytes, hasLength, bodyLen, initialized, shutdown, exitCode>>

\* readHeaderLine (transport.go:174-218): final ReadSlice('\n') chunk (1..BufSize bytes) completes header line.
ReadHeaderLineEnd(chunkLen, kind, n) ==
    /\ exitCode = -1
    /\ fPC \in {"Headers", "LineChunking"}
    /\ chunkLen \in 1..BufSize
    /\ kind \in {"empty", "contentLength", "other", "malformed"}
    /\ (kind = "empty" => (lineBytes = 0 /\ chunkLen = 1))
    /\ n \in (IF kind = "contentLength" THEN 0..(MaxBodyBytes + 1) ELSE {0})
    /\ LET remaining == MaxHeaderBytes - headerBytes
           lineTotal == lineBytes + chunkLen
       IN IF lineTotal > remaining THEN
              /\ fPC'       = "FrameErr"
              /\ lineBytes' = 0
              /\ UNCHANGED <<headerBytes, hasLength, bodyLen>>
          ELSE IF kind = "empty" THEN
              /\ headerBytes' = headerBytes + lineTotal
              /\ lineBytes'   = 0
              /\ fPC'         = IF ~hasLength \/ bodyLen < 0 \/ bodyLen > MaxBodyBytes
                                THEN "FrameErr"
                                ELSE "Body"
              /\ UNCHANGED <<hasLength, bodyLen>>
          ELSE IF kind = "contentLength" THEN
              /\ headerBytes' = headerBytes + lineTotal
              /\ lineBytes'   = 0
              /\ IF hasLength THEN
                     /\ fPC' = "FrameErr"
                     /\ UNCHANGED <<hasLength, bodyLen>>
                 ELSE
                     /\ fPC'       = "Headers"
                     /\ hasLength' = TRUE
                     /\ bodyLen'   = n
          ELSE IF kind = "other" THEN
              /\ headerBytes' = headerBytes + lineTotal
              /\ lineBytes'   = 0
              /\ fPC'         = "Headers"
              /\ UNCHANGED <<hasLength, bodyLen>>
          ELSE
              /\ headerBytes' = headerBytes + lineTotal
              /\ lineBytes'   = 0
              /\ fPC'         = "FrameErr"
              /\ UNCHANGED <<hasLength, bodyLen>>
    /\ UNCHANGED <<initialized, shutdown, exitCode>>

\* Clean EOF at message boundary vs truncated EOF mid-headers, mid-chunked-line, or mid-body.
ReadTruncatedOrEOF ==
    /\ exitCode = -1
    /\ fPC \in {"Headers", "LineChunking", "Body"}
    /\ fPC'       = IF fPC = "Headers" /\ headerBytes = 0 /\ lineBytes = 0 THEN "EOF" ELSE "FrameErr"
    /\ lineBytes' = 0
    /\ UNCHANGED <<headerBytes, hasLength, bodyLen, initialized, shutdown, exitCode>>

FinishBody(validJSON) ==
    /\ exitCode = -1
    /\ fPC = "Body"
    /\ validJSON \in BOOLEAN
    /\ fPC' = IF validJSON THEN "Parsed" ELSE "FrameErr"
    /\ UNCHANGED <<headerBytes, lineBytes, hasLength, bodyLen, initialized, shutdown, exitCode>>

DispatchParsed(method) ==
    /\ exitCode = -1
    /\ fPC = "Parsed"
    /\ method \in {"initialize", "shutdown", "exit", "other"}
    /\ IF method = "exit" THEN
           /\ exitCode' = IF shutdown THEN 0 ELSE 2
           /\ UNCHANGED <<initialized, shutdown>>
       ELSE IF method = "initialize" /\ ~initialized THEN
           /\ initialized' = TRUE
           /\ UNCHANGED <<shutdown, exitCode>>
       ELSE IF method = "shutdown" /\ initialized /\ ~shutdown THEN
           /\ shutdown' = TRUE
           /\ UNCHANGED <<initialized, exitCode>>
       ELSE
           UNCHANGED <<initialized, shutdown, exitCode>>
    /\ fPC'         = "Headers"
    /\ headerBytes' = 0
    /\ lineBytes'   = 0
    /\ hasLength'   = FALSE
    /\ bodyLen'     = -1

HandleEOFOrFrameErr ==
    /\ exitCode = -1
    /\ fPC \in {"EOF", "FrameErr"}
    /\ exitCode' = IF shutdown THEN 0 ELSE 2
    /\ UNCHANGED <<fPC, headerBytes, lineBytes, hasLength, bodyLen, initialized, shutdown>>

DoneStutter ==
    /\ exitCode # -1
    /\ UNCHANGED vars

Next ==
    \/ ReadLineChunkErrBufferFull
    \/ \E cl \in 1..BufSize, k \in {"empty", "contentLength", "other", "malformed"}, n \in 0..(MaxBodyBytes + 1) :
           ReadHeaderLineEnd(cl, k, n)
    \/ ReadTruncatedOrEOF
    \/ \E ok \in BOOLEAN : FinishBody(ok)
    \/ \E m \in {"initialize", "shutdown", "exit", "other"} : DispatchParsed(m)
    \/ HandleEOFOrFrameErr
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* INVARIANTS

HeaderBytesWithinLimit ==
    (fPC \in {"Headers", "LineChunking", "Body", "Parsed"}) =>
        (headerBytes + lineBytes <= MaxHeaderBytes)

BodyWithinLimit ==
    (fPC \in {"Body", "Parsed"}) => (hasLength /\ bodyLen \in 0..MaxBodyBytes)

CleanExitRequiresShutdown ==
    (exitCode = 0) => shutdown

PrematureExitAlwaysCode2 ==
    (exitCode # -1 /\ ~shutdown) => (exitCode = 2)

ShutdownRequiresInitialize ==
    shutdown => initialized

=============================================================================
