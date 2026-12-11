package vmhost

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"

	"github.com/sengirunners/potluck/boxport"
	"github.com/sengirunners/potluck/protocol"
)

// streamLayer is a layer whose Exec, given one socket as the guest command's
// stdin and stdout, carries both ways at once, hands the caller's end on to
// the command, and ends the command with the VM (docs/vm-layers.md says when
// a layer may call itself one). describe lists the stream verb for such a
// layer alone; on any other, stream answers not_implemented and a caller
// uses port calls.
type streamLayer interface{ ExecCarriesStreams() }

func (d *drv) streams() bool {
	_, ok := d.vm.(streamLayer)
	return ok
}

// streamSock is the socket a stream call was given, or why it has none.
type streamSock struct {
	f   *os.File
	err error
}

// takeStreamSock takes the call's socket (boxport.StreamSocket). dispatch
// calls it before anything else of a stream call: a sweep starts programs,
// and none of them may hold a copy.
func takeStreamSock() streamSock {
	f, err := boxport.StreamSocket()
	return streamSock{f, err}
}

func (s streamSock) Close() {
	if s.f != nil {
		s.f.Close()
	}
}

// stream joins the caller's socket to a port inside the guest
// (protocol.VerbStream); readyBox owns the lease check. The relay is a
// command of the guest's, so it ends with the guest.
func (d *drv) stream(handle string, raw json.RawMessage, sock streamSock) (any, error) {
	if !d.streams() {
		return nil, refuse("not_implemented", "vm=%s carries no port stream", d.cfg.VM)
	}
	var req protocol.StreamRequest
	if json.Unmarshal(raw, &req) != nil || req.Port < 1 || req.Port > 65535 {
		return nil, refuse("bad_request", "stream needs a port in 1..65535")
	}
	if sock.err != nil {
		return nil, refuse("bad_request", "stream needs its caller's socket: %v", sock.err)
	}
	r, err := d.readyBox(handle)
	if err != nil {
		return nil, err
	}
	err = boxport.Stream(req.Port, sock.f, func(in io.Reader, out, errout io.Writer, argv ...string) *exec.Cmd {
		return d.vm.Exec(r.VM, in, out, errout, argv...)
	})
	if err != nil {
		return nil, refuse("unavailable", "sandbox port stream failed: %v", err)
	}
	return struct{}{}, nil
}
