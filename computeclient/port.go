package computeclient

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/portstream"
	"github.com/sengirunners/potluck/protocol"
)

// DialRunTargetPort connects only to the sandbox's own loopback TCP port,
// with the same holder checks as exec. It asks the daemon for a port stream,
// one connection that carries the port's bytes; where there is none (a
// binding another machine serves, a driver or a daemon without it) it uses
// bounded port calls through the relay path instead. Keep ctx alive until
// the connection is closed: it ends when ctx does. A port stream has no
// deadlines (its Set calls answer errors.ErrUnsupported), and it ends when
// the port's peer ends its side; port calls go on carrying what the caller
// writes to a peer that has only stopped sending.
func DialRunTargetPort(ctx context.Context, c *client.Client, target, id string, port int) (net.Conn, error) {
	path := runTargetPath(target) + "/handles/" + client.Seg(id) + "/port"
	rwc, err := c.Upgrade(ctx, path+"/"+strconv.Itoa(port), computeapi.PortStreamProtocol)
	if err == nil {
		return streamConn{rwc, context.AfterFunc(ctx, func() { rwc.Close() })}, nil
	}
	// not_found: a daemon without the route answers it, and so does a handle
	// there is none of, which the port call then says for itself.
	if !api.IsCode(err, api.CodeNotImplemented) && !api.IsCode(err, api.CodeNotFound) {
		return nil, err
	}
	return portstream.Dial(ctx, port, func(ctx context.Context, req protocol.PortRequest) (protocol.PortResult, error) {
		var out protocol.PortResult
		err := c.Do(ctx, "POST", path, req, &out)
		return out, err
	})
}

// streamConn is a port stream as a net.Conn; ended stops its dial's context
// from closing it.
type streamConn struct {
	io.ReadWriteCloser
	ended func() bool
}

func (c streamConn) Close() error {
	c.ended()
	return c.ReadWriteCloser.Close()
}

func (streamConn) LocalAddr() net.Addr              { return streamAddr("potluck") }
func (streamConn) RemoteAddr() net.Addr             { return streamAddr("sandbox-loopback") }
func (streamConn) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (streamConn) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (streamConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

type streamAddr string

func (streamAddr) Network() string  { return "potluck-port" }
func (a streamAddr) String() string { return string(a) }

func PublishRunTargetPreview(ctx context.Context, c *client.Client, target, id string, req computeapi.PreviewRequest) (computeapi.Preview, error) {
	var out computeapi.Preview
	err := c.Do(ctx, "POST", runTargetPath(target)+"/handles/"+client.Seg(id)+"/previews", req, &out)
	return out, err
}
func RunTargetPreviews(ctx context.Context, c *client.Client, target, id string) (computeapi.PreviewList, error) {
	var out computeapi.PreviewList
	err := c.Do(ctx, "GET", runTargetPath(target)+"/handles/"+client.Seg(id)+"/previews", nil, &out)
	return out, err
}
func RevokeRunTargetPreview(ctx context.Context, c *client.Client, target, id, preview string) error {
	return c.Do(ctx, "POST", runTargetPath(target)+"/handles/"+client.Seg(id)+"/previews", computeapi.PreviewRequest{Revoke: preview}, nil)
}
