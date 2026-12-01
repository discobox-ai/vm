package guest

import (
	"bytes"
	"net/http"

	"github.com/discobox-ai/vm/pkg/machine"
)

// errorCodeHeader adds sentinel identity without changing the text body or
// status older clients read. Missing and unknown codes carry no identity.
const errorCodeHeader = "Disco-Vm-Error-Code"

type remoteError struct {
	msg string
	err error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.err }

// errorPayload is a FrameError's payload for err: its message, any NUL in
// it dropped, then, where err wraps a machine sentinel, a NUL and its code
// (machine.ErrorCode). An older client reads the whole payload as the
// message, the code included.
func errorPayload(err error) []byte {
	msg := bytes.ReplaceAll([]byte(err.Error()), []byte{0}, nil)
	if code := machine.ErrorCode(err); code != "" {
		msg = append(append(msg, 0), code...)
	}
	return msg
}

// frameError is the error a FrameError's payload carries: its message, up
// to the first NUL, wrapping the sentinel the code after it names. A payload
// with no code, an older server's or the agent's, or an unknown code,
// carries no sentinel.
func frameError(payload []byte) error {
	msg, code, _ := bytes.Cut(payload, []byte{0})
	return &remoteError{msg: "guest: exec: " + string(msg), err: machine.ErrorSentinel(string(code))}
}

func responseError(resp *http.Response, msg string) error {
	return &remoteError{msg: msg, err: machine.ErrorSentinel(resp.Header.Get(errorCodeHeader))}
}
