package protocol

// VerbPort moves bounded TCP pages through the ordinary lease and relay path.
// A driver only connects to 127.0.0.1 inside the named sandbox.
const VerbPort = "port"
const PortPage = 64 << 10

type PortRequest struct {
	Op     string `json:"op"`
	Port   int    `json:"port,omitempty"`
	Stream string `json:"stream,omitempty"`
	Data   []byte `json:"data,omitempty"`
}
type PortResult struct {
	Stream string `json:"stream,omitempty"`
	Data   []byte `json:"data,omitempty"`
	EOF    bool   `json:"eof,omitempty"`
}

// VerbStream joins one socket the caller gives the driver to a TCP port
// inside the named sandbox, for as long as both ends keep it (docs/protocol.md,
// Sandbox port streams). As VerbPort, a driver only connects to 127.0.0.1
// inside that sandbox.
const VerbStream = "stream"

// StreamFDEnv is the environment variable that names the driver's open file
// descriptor of the stream's socket.
const StreamFDEnv = "POTLUCK_STREAM_FD"

// StreamReady is the first byte the driver's side sends on the socket, once
// it is connected to the port. A socket that ends before it never was.
const StreamReady = '1'

type StreamRequest struct {
	Port int `json:"port"`
}
