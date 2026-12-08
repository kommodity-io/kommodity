package reconciler

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	dockerapi "github.com/docker/docker/api/types"
	dockercontainer "github.com/docker/docker/api/types/container"
	dockerimage "github.com/docker/docker/api/types/image"
	dockernetwork "github.com/docker/docker/api/types/network"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
)

const (
	// maintenanceBridgeImage is the stdio bridge used when the machine
	// container's network is unreachable from where kommodity runs
	// (e.g. macOS host with a podman/docker machine VM).
	maintenanceBridgeImage = "alpine/socat:1.8.0.3"

	// maintenanceBridgeDialTimeout bounds a direct dial attempt before
	// falling back to the container bridge.
	maintenanceBridgeDialTimeout = 3 * time.Second

	// dockerStreamHeaderSize is the docker attach multiplexing header.
	dockerStreamHeaderSize = 8
)

// maintenanceAddress renders the maintenance API address for a node IP.
func maintenanceAddress(ip string) string {
	return net.JoinHostPort(ip, strconv.Itoa(dockerTalosMaintenancePort))
}

// bridgedMaintenanceDialer dials the maintenance API directly when the
// container network is reachable, and otherwise bridges through a helper
// container sharing the machine's network namespace (docker stdio attach).
type bridgedMaintenanceDialer struct {
	runtime maintenanceBridgeRuntime
}

// maintenanceBridgeRuntime is the docker API subset used by the bridge
// (satisfied by *dockerclient.Client).
type maintenanceBridgeRuntime interface {
	ContainerCreate(
		ctx context.Context,
		config *dockercontainer.Config,
		hostConfig *dockercontainer.HostConfig,
		networkingConfig *dockernetwork.NetworkingConfig,
		platform *ocispec.Platform,
		containerName string,
	) (dockercontainer.CreateResponse, error)
	ContainerAttach(
		ctx context.Context,
		containerID string,
		options dockercontainer.AttachOptions,
	) (dockerapi.HijackedResponse, error)
	ContainerStart(ctx context.Context, containerID string, options dockercontainer.StartOptions) error
	ContainerRemove(ctx context.Context, containerID string, options dockercontainer.RemoveOptions) error
	ImagePull(ctx context.Context, ref string, options dockerimage.PullOptions) (io.ReadCloser, error)
}

// Dial connects to address, falling back to a netns bridge on failure.
func (d *bridgedMaintenanceDialer) Dial(
	ctx context.Context,
	containerName string,
	address string,
) (net.Conn, error) {
	directDialer := &net.Dialer{Timeout: maintenanceBridgeDialTimeout}

	conn, err := directDialer.DialContext(ctx, "tcp", address)
	if err == nil {
		return conn, nil
	}

	return d.bridge(ctx, containerName)
}

// bridge creates a helper container in the machine's network namespace and
// pipes its stdio to the maintenance API over socat.
func (d *bridgedMaintenanceDialer) bridge(ctx context.Context, containerName string) (net.Conn, error) {
	pullErr := d.pullBridgeImage(ctx)
	if pullErr != nil {
		return nil, pullErr
	}

	bridgeName := containerName + "-maintenance-bridge"

	// Best effort: a stale bridge from an earlier attempt must not block.
	err := d.runtime.ContainerRemove(ctx, bridgeName, dockercontainer.RemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return nil, fmt.Errorf("failed to remove stale maintenance bridge: %w", err)
	}

	created, err := d.runtime.ContainerCreate(
		ctx,
		&dockercontainer.Config{
			Image:       maintenanceBridgeImage,
			Cmd:         []string{"-t", "300", "-", "TCP:127.0.0.1:" + strconv.Itoa(dockerTalosMaintenancePort)},
			OpenStdin:   true,
			StdinOnce:   true,
			AttachStdin: true,
		},
		&dockercontainer.HostConfig{
			// Sharing the machine's netns makes the maintenance API
			// reachable as 127.0.0.1:50000 inside the bridge.
			NetworkMode: dockercontainer.NetworkMode("container:" + containerName),
		},
		nil,
		nil,
		bridgeName,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create maintenance bridge: %w", err)
	}

	hijacked, err := d.runtime.ContainerAttach(ctx, created.ID, dockercontainer.AttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
	})
	if err != nil {
		removeErr := d.runtime.ContainerRemove(ctx, created.ID, dockercontainer.RemoveOptions{Force: true})

		return nil, fmt.Errorf("failed to attach to maintenance bridge: %w (remove: %w)", err, removeErr)
	}

	err = d.runtime.ContainerStart(ctx, created.ID, dockercontainer.StartOptions{})
	if err != nil {
		hijacked.Close()

		removeErr := d.runtime.ContainerRemove(ctx, created.ID, dockercontainer.RemoveOptions{Force: true})

		return nil, fmt.Errorf("failed to start maintenance bridge: %w (remove: %w)", err, removeErr)
	}

	return &bridgeConn{
		hijacked:    hijacked,
		runtime:     d.runtime,
		containerID: created.ID,
	}, nil
}

// pullBridgeImage ensures the bridge image exists locally.
func (d *bridgedMaintenanceDialer) pullBridgeImage(ctx context.Context) error {
	pullBody, err := d.runtime.ImagePull(ctx, maintenanceBridgeImage, dockerimage.PullOptions{})
	if err != nil {
		return fmt.Errorf("failed to pull maintenance bridge image: %w", err)
	}

	defer pullBody.Close() //nolint:errcheck // drained below; close failure is not actionable

	_, copyErr := io.Copy(io.Discard, pullBody)
	if copyErr != nil {
		return fmt.Errorf("failed to drain maintenance bridge image pull: %w", copyErr)
	}

	return nil
}

// bridgeConn adapts a hijacked docker attach stream to net.Conn. The read
// side demultiplexes docker's 8-byte stream frames (carrying any leftover
// across Read calls); the write side is raw.
type bridgeConn struct {
	hijacked    dockerapi.HijackedResponse
	runtime     maintenanceBridgeRuntime
	containerID string

	// leftover holds unread bytes from the last attach frame.
	leftover []byte
}

// Read demultiplexes docker attach frames into gRPC bytes.
func (c *bridgeConn) Read(buf []byte) (int, error) {
	if len(c.leftover) > 0 {
		copied := copy(buf, c.leftover)
		c.leftover = c.leftover[copied:]

		return copied, nil
	}

	header := make([]byte, dockerStreamHeaderSize)

	_, err := io.ReadFull(c.hijacked.Reader, header)
	if err != nil {
		return 0, fmt.Errorf("failed to read attach frame header: %w", err)
	}

	size := binary.BigEndian.Uint32(header[4:dockerStreamHeaderSize])
	if size == 0 {
		// Empty frame (heartbeat/resize event): skip and read the next one.
		return c.Read(buf)
	}

	frame := make([]byte, size)

	_, err = io.ReadFull(c.hijacked.Reader, frame)
	if err != nil {
		return 0, fmt.Errorf("failed to read attach frame payload: %w", err)
	}

	copied := copy(buf, frame)
	c.leftover = frame[copied:]

	return copied, nil
}

// Write sends raw bytes to the container's stdin.
func (c *bridgeConn) Write(buf []byte) (int, error) {
	written, err := c.hijacked.Conn.Write(buf)
	if err != nil {
		return written, fmt.Errorf("failed to write to maintenance bridge: %w", err)
	}

	return written, nil
}

// Close tears down the bridge container and the attach stream.
func (c *bridgeConn) Close() error {
	c.hijacked.Close()

	removeErr := c.runtime.ContainerRemove(context.Background(), c.containerID, dockercontainer.RemoveOptions{Force: true})
	if removeErr != nil && !cerrdefs.IsNotFound(removeErr) {
		return fmt.Errorf("failed to remove maintenance bridge: %w", removeErr)
	}

	return nil
}

// LocalAddr satisfies net.Conn; the bridge has no meaningful address.
func (c *bridgeConn) LocalAddr() net.Addr { return bridgeAddr{} }

// RemoteAddr satisfies net.Conn; the bridge has no meaningful address.
func (c *bridgeConn) RemoteAddr() net.Addr { return bridgeAddr{} }

// SetDeadline is a no-op: docker attach streams have no deadlines.
func (c *bridgeConn) SetDeadline(_ time.Time) error { return nil }

// SetReadDeadline is a no-op: docker attach streams have no deadlines.
func (c *bridgeConn) SetReadDeadline(_ time.Time) error { return nil }

// SetWriteDeadline is a no-op: docker attach streams have no deadlines.
func (c *bridgeConn) SetWriteDeadline(_ time.Time) error { return nil }

// bridgeAddr is the bridgeConn's placeholder address.
type bridgeAddr struct{}

// Network returns the placeholder network name.
func (bridgeAddr) Network() string { return "docker" }

// String returns the placeholder address string.
func (bridgeAddr) String() string { return "maintenance-bridge" }

// maintenanceDialerOption binds a dialer to a specific machine container.
type maintenanceDialerOption struct {
	dialer       *bridgedMaintenanceDialer
	containerRef string
}

// grpcDialOption returns the grpc dial option routing maintenance-API
// traffic through the bridged dialer for the given machine container.
func (o maintenanceDialerOption) grpcDialOption() grpc.DialOption {
	return grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return o.dialer.Dial(ctx, o.containerRef, maintenanceAddress("127.0.0.1"))
	})
}
