package main

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	driverName = "shared.ccm-e2e"
	socket     = "/csi/csi.sock"
	// Every node of the test sees the same directory here.
	shared = "/ccm-e2e"
)

// driver keeps a volume as a directory all nodes share. Like network storage
// that attaches to one node at a time, it refuses to attach a volume that is
// attached elsewhere, and to mount one that is not attached to its node.
//
// It does not keep a node that lost a volume from writing on: whether the old pod
// was really gone is what the test has to find out.
type driver struct {
	csi.UnimplementedIdentityServer
	csi.UnimplementedControllerServer
	csi.UnimplementedNodeServer
	node string
}

func serveDriver() error {
	d := &driver{node: os.Getenv("NODE_NAME")}
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, dir := range []string{"volumes", "attached"} {
		if err := os.MkdirAll(filepath.Join(shared, dir), 0o777); err != nil {
			return err
		}
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (any, error) {
		answer, err := handle(ctx, request)
		if name := filepath.Base(info.FullMethod); err != nil || strings.Contains(name, "publish") || strings.Contains(name, "Publish") {
			log.Printf("%s %v: %v", name, request, err)
		}
		return answer, err
	}))
	csi.RegisterIdentityServer(server, d)
	csi.RegisterControllerServer(server, d)
	csi.RegisterNodeServer(server, d)
	return server.Serve(listener)
}

func (*driver) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: driverName, VendorVersion: "1"}, nil
}

func (*driver) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{Capabilities: []*csi.PluginCapability{{Type: &csi.PluginCapability_Service_{
		Service: &csi.PluginCapability_Service{Type: csi.PluginCapability_Service_CONTROLLER_SERVICE}}}}}, nil
}

func (*driver) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{}, nil
}

func (*driver) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	return &csi.ControllerGetCapabilitiesResponse{Capabilities: []*csi.ControllerServiceCapability{{Type: &csi.ControllerServiceCapability_Rpc{
		Rpc: &csi.ControllerServiceCapability_RPC{Type: csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME}}}}}, nil
}

func attachedFile(volume string) string {
	return filepath.Join(shared, "attached", filepath.Base(volume))
}

func attachedTo(volume string) (string, error) {
	node, err := os.ReadFile(attachedFile(volume))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(node), err
}

func (*driver) ControllerPublishVolume(_ context.Context, r *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	node, err := attachedTo(r.VolumeId)
	if err != nil {
		return nil, err
	}
	switch node {
	case r.NodeId:
	case "":
		// Fails when another copy was faster.
		file, err := os.OpenFile(attachedFile(r.VolumeId), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		if err != nil {
			return nil, err
		}
		if _, err := file.WriteString(r.NodeId); err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "volume %s is still attached to %s", r.VolumeId, node)
	}
	return &csi.ControllerPublishVolumeResponse{}, nil
}

func (*driver) ControllerUnpublishVolume(_ context.Context, r *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	node, err := attachedTo(r.VolumeId)
	if err != nil {
		return nil, err
	}
	if node == r.NodeId {
		if err := os.Remove(attachedFile(r.VolumeId)); err != nil {
			return nil, err
		}
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

func (d *driver) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: d.node}, nil
}

func (*driver) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{}, nil
}

func mounted(path string) bool {
	table, _ := os.ReadFile("/proc/self/mountinfo")
	return strings.Contains(string(table), " "+path+" ")
}

func (d *driver) NodePublishVolume(_ context.Context, r *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	node, err := attachedTo(r.VolumeId)
	if err != nil {
		return nil, err
	}
	if node != d.node {
		return nil, status.Errorf(codes.FailedPrecondition, "volume %s is attached to %q, not to %s", r.VolumeId, node, d.node)
	}
	volume := filepath.Join(shared, "volumes", filepath.Base(r.VolumeId))
	for _, dir := range []string{volume, r.TargetPath} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			return nil, err
		}
	}
	if !mounted(r.TargetPath) {
		if output, err := exec.Command("mount", "-o", "bind", volume, r.TargetPath).CombinedOutput(); err != nil {
			return nil, status.Errorf(codes.Internal, "mount: %v: %s", err, output)
		}
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (*driver) NodeUnpublishVolume(_ context.Context, r *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if mounted(r.TargetPath) {
		if output, err := exec.Command("umount", r.TargetPath).CombinedOutput(); err != nil {
			return nil, status.Errorf(codes.Internal, "umount: %v: %s", err, output)
		}
	}
	// Removes an empty directory only, so never what is in a volume.
	if err := syscall.Rmdir(r.TargetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}
