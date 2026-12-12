-------------------------- MODULE TransportFraming --------------------------
(*
 * Faithful TLA+ finite-state model of internal/lsp/transport.go (readMessage)
 * and internal/lsp/server.go (readLoop + exit code on EOF / exit before shutdown).
 *
 * @go: internal/lsp/transport.go:171-210 (readMessage)
 * @go: internal/lsp/server.go:218-281 (readLoop, exit/EOF exit code protocol)
 *)
EXTENDS Integers

CONSTANTS
    MaxHeaderBytes, \* 8192 in Go; small bound e.g. 4 in model
    MaxBodyBytes    \* 10 MiB in Go; small bound e.g. 4 in model

VARIABLES
    \* Frame parser state
    fPC,            \* "Headers" | "Body" | "Parsed" | "FrameErr"
    headerBytes,    \* 0..MaxHeaderBytes+1
    hasLength,      \* BOOLEAN
    bodyLen,        \* -1..MaxBodyBytes+1

    \* Server shutdown/exit protocol state
    initialized,    \* BOOLEAN
    shutdown,       \* BOOLEAN
    exitCode        \* -1 (running) | 0 | 2

vars == <<fPC, headerBytes, hasLength, bodyLen, initialized, shutdown, exitCode>>

Init ==
    /\ fPC = "Headers"
    /\ headerBytes = 0
    /\ hasLength = FALSE
    /\ bodyLen = -1
    /\ initialized = FALSE
    /\ shutdown = FALSE
    /\ exitCode = -1

ReadOtherHeader ==
    /\ exitCode = -1
    /\ fPC = "Headers"
    /\ IF headerBytes + 1 > MaxHeaderBytes THEN
           fPC' = "FrameErr"
           /\ headerBytes' = headerBytes + 1
       ELSE
           headerBytes' = headerBytes + 1
           /\ UNCHANGED fPC
    /\ UNCHANGED <<hasLength, bodyLen, initialized, shutdown, exitCode>>

ReadContentLength(n) ==
    /\ exitCode = -1
    /\ fPC = "Headers"
    /\ n \in 0..(MaxBodyBytes + 1)
    /\ IF headerBytes + 1 > MaxHeaderBytes \/ hasLength THEN
           /\ fPC' = "FrameErr"
           /\ headerBytes' = headerBytes + 1
           /\ UNCHANGED <<hasLength, bodyLen>>
       ELSE
           /\ headerBytes' = headerBytes + 1
           /\ hasLength'   = TRUE
           /\ bodyLen'     = n
           /\ UNCHANGED fPC
    /\ UNCHANGED <<initialized, shutdown, exitCode>>

EndHeaders ==
    /\ exitCode = -1
    /\ fPC = "Headers"
    /\ IF headerBytes + 1 > MaxHeaderBytes \/ ~hasLength \/ bodyLen < 0 \/ bodyLen > MaxBodyBytes THEN
           fPC' = "FrameErr"
       ELSE
           fPC' = "Body"
    /\ UNCHANGED <<headerBytes, hasLength, bodyLen, initialized, shutdown, exitCode>>

FinishBody(validJSON) ==
    /\ exitCode = -1
    /\ fPC = "Body"
    /\ validJSON \in BOOLEAN
    /\ fPC' = IF validJSON THEN "Parsed" ELSE "FrameErr"
    /\ UNCHANGED <<headerBytes, hasLength, bodyLen, initialized, shutdown, exitCode>>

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
    /\ fPC' = "Headers"
    /\ headerBytes' = 0
    /\ hasLength' = FALSE
    /\ bodyLen' = -1

HandleEOFOrFrameErr ==
    /\ exitCode = -1
    /\ fPC \in {"Headers", "FrameErr"}
    /\ exitCode' = IF shutdown THEN 0 ELSE 2
    /\ UNCHANGED <<fPC, headerBytes, hasLength, bodyLen, initialized, shutdown>>

DoneStutter ==
    /\ exitCode # -1
    /\ UNCHANGED vars

Next ==
    \/ ReadOtherHeader
    \/ \E n \in 0..(MaxBodyBytes + 1) : ReadContentLength(n)
    \/ EndHeaders
    \/ \E ok \in BOOLEAN : FinishBody(ok)
    \/ \E m \in {"initialize", "shutdown", "exit", "other"} : DispatchParsed(m)
    \/ HandleEOFOrFrameErr
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

\* INVARIANTS
BodyWithinLimit ==
    (fPC \in {"Body", "Parsed"}) => (hasLength /\ bodyLen \in 0..MaxBodyBytes)

CleanExitRequiresShutdown ==
    (exitCode = 0) => shutdown

PrematureExitAlwaysCode2 ==
    (exitCode # -1 /\ ~shutdown) => (exitCode = 2)

ShutdownRequiresInitialize ==
    shutdown => initialized

=============================================================================
