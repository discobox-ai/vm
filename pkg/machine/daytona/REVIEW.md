# pkg/machine/daytona review notes

- **Output made whole from a command's log is text only.** The toolbox
  gives a command's output twice: streamed as raw bytes over a WebSocket,
  and as its logs, JSON strings in which `encoding/json` writes every byte
  that isn't UTF-8 as U+FFFD (3 bytes). The first version topped up a
  stream that stopped early by offsetting the streamed byte count into the
  logs. For binary output (`cat /bin/ls`, a `tar` to stdout) the two
  lengths differ, so it appended replacement characters after output that
  was already whole, or cut the tail at the wrong place, and exited 0.
  `streamed` now follows the stream in the log's form (each invalid byte a
  U+FFFD, a rune split across messages held until it is whole) and keeps a
  hash of it. The log is used only past what the stream gave, only where it
  agrees with it, and only for text. A rest after output that wasn't UTF-8,
  or one with U+FFFD in it, fails the exec instead
  (`TestBinaryOutputIsWholeOrAnError`).
