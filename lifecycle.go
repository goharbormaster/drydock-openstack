package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

var errServerNotFound = errors.New("server not found")

// splitCommaList parses a comma-separated additional-field value:
// trims entries, drops empties, de-duplicates preserving order.
func splitCommaList(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		v := strings.TrimSpace(part)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// nodeIndexFromName extracts the 0-based node index from a generated
// node name (`...-03.k8s.local` → 2). Unparseable names yield 0.
func nodeIndexFromName(name string) int {
	base := name
	if i := strings.Index(base, "."); i >= 0 {
		base = base[:i]
	}
	parts := strings.Split(base, "-")
	n, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil || n < 1 {
		return 0
	}
	return n - 1
}

const httpGet = "GET"

type novaAddress struct {
	Addr string `json:"addr"`
	Type string `json:"OS-EXT-IPS:type"` // fixed|floating
}

type novaServer struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // BUILD|ACTIVE|SHUTOFF|ERROR|DELETED…
	Fault  *struct {
		Message string `json:"message"`
	} `json:"fault"`
	Addresses       map[string][]novaAddress `json:"addresses"`
	AttachedVolumes []struct {
		ID string `json:"id"`
	} `json:"os-extended-volumes:volumes_attached"`
}

type novaFlavor struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	VCPUs int    `json:"vcpus"`
	RAM   int    `json:"ram"` // MiB
}

func (c *OpenStackClient) novaBase(ctx context.Context) (string, error) {
	if err := c.endpoints(ctx); err != nil {
		return "", err
	}
	return c.serviceURL("nova"), nil
}

func (c *OpenStackClient) getServer(ctx context.Context, id string) (*novaServer, error) {
	base, err := c.novaBase(ctx)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Server novaServer `json:"server"`
	}
	if err := c.doJSON(ctx, base, httpGet, "/servers/"+url.PathEscape(id), nil, &resp); err != nil {
		return nil, err
	}
	return &resp.Server, nil
}

func (c *OpenStackClient) findServerByName(ctx context.Context, name string) (*novaServer, error) {
	base, err := c.novaBase(ctx)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Servers []novaServer `json:"servers"`
	}
	path := "/servers/detail?name=" + url.QueryEscape(name)
	if err := c.doJSON(ctx, base, httpGet, path, nil, &resp); err != nil {
		return nil, err
	}
	for i := range resp.Servers {
		if resp.Servers[i].Name == name {
			return &resp.Servers[i], nil
		}
	}
	return nil, errServerNotFound
}

// waitServerStatus polls until the server reaches one of want, the
// server reports ERROR (fault returned), or ctx expires.
func (c *OpenStackClient) waitServerStatus(ctx context.Context, id string, want ...string) (*novaServer, error) {
	for {
		srv, err := c.getServer(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, w := range want {
			if srv.Status == w {
				return srv, nil
			}
		}
		if srv.Status == "ERROR" {
			msg := "unknown error"
			if srv.Fault != nil && srv.Fault.Message != "" {
				msg = srv.Fault.Message
			}
			return srv, fmt.Errorf("server %s entered ERROR state: %s", id, msg)
		}
		select {
		case <-ctx.Done():
			return srv, ctx.Err()
		case <-time.After(c.serverPoll()):
		}
	}
}

func isUUID(s string) bool {
	if len(s) != 36 || strings.Count(s, "-") != 4 {
		return false
	}
	for _, r := range s {
		if r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			continue
		}
		return false
	}
	return true
}

// resolveFlavorID picks the flavor: explicit additional.flavor
// (name or ID) wins; otherwise the smallest flavor fitting cpu/RAM.
func (c *OpenStackClient) resolveFlavorID(ctx context.Context, cpu, ramMB int) (string, error) {
	base, err := c.novaBase(ctx)
	if err != nil {
		return "", err
	}
	var resp struct {
		Flavors []novaFlavor `json:"flavors"`
	}
	if err := c.doJSON(ctx, base, httpGet, "/flavors/detail", nil, &resp); err != nil {
		return "", err
	}
	if want := strings.TrimSpace(c.additional["flavor"]); want != "" {
		for _, f := range resp.Flavors {
			if f.ID == want || f.Name == want {
				return f.ID, nil
			}
		}
		return "", fmt.Errorf("flavor %q not found", want)
	}
	var fits []novaFlavor
	for _, f := range resp.Flavors {
		if f.VCPUs >= cpu && f.RAM >= ramMB {
			fits = append(fits, f)
		}
	}
	if len(fits) == 0 {
		return "", fmt.Errorf("no flavor fits %d CPU / %d MiB RAM; set the flavor additional field explicitly", cpu, ramMB)
	}
	sort.Slice(fits, func(i, j int) bool {
		if fits[i].VCPUs != fits[j].VCPUs {
			return fits[i].VCPUs < fits[j].VCPUs
		}
		return fits[i].RAM < fits[j].RAM
	})
	return fits[0].ID, nil
}

// resolveImageID maps an image name to its Glance ID (UUIDs pass
// through). Falls back to Nova's legacy image list.
func (c *OpenStackClient) resolveImageID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("no image given: set the deploy template or the image additional field")
	}
	if isUUID(ref) {
		return ref, nil
	}
	if err := c.endpoints(ctx); err != nil {
		return "", err
	}
	type glanceImage struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	var resp struct {
		Images []glanceImage `json:"images"`
	}
	path := "/images?name=" + url.QueryEscape(ref) + "&status=active"
	if err := c.doJSON(ctx, c.serviceURL("glance"), httpGet, path, nil, &resp); err != nil {
		return "", fmt.Errorf("resolving image %q via Glance: %w", ref, err)
	}
	for _, img := range resp.Images {
		if img.Name == ref {
			return img.ID, nil
		}
	}
	if len(resp.Images) > 0 {
		return resp.Images[0].ID, nil
	}
	return "", fmt.Errorf("image %q not found in Glance", ref)
}

// resolveNetworkID maps a Neutron network name to its ID (UUIDs pass
// through). Empty ref is an error: the network must be explicit.
func (c *OpenStackClient) resolveNetworkID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("no network given: set the networks additional field (Neutron network ID or name)")
	}
	if isUUID(ref) {
		return ref, nil
	}
	if err := c.endpoints(ctx); err != nil {
		return "", err
	}
	var resp struct {
		Networks []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"networks"`
	}
	path := "/networks?name=" + url.QueryEscape(ref)
	if err := c.doJSON(ctx, c.serviceURL("neutron"), httpGet, path, nil, &resp); err != nil {
		return "", fmt.Errorf("resolving network %q via Neutron: %w", ref, err)
	}
	for _, n := range resp.Networks {
		if n.Name == ref {
			return n.ID, nil
		}
	}
	if len(resp.Networks) > 0 {
		return resp.Networks[0].ID, nil
	}
	return "", fmt.Errorf("network %q not found in Neutron", ref)
}

func (c *OpenStackClient) serverAction(ctx context.Context, id, action string, body any) error {
	base, err := c.novaBase(ctx)
	if err != nil {
		return err
	}
	payload := map[string]any{action: body}
	return c.doJSON(ctx, base, http.MethodPost, "/servers/"+url.PathEscape(id)+"/action", payload, nil)
}

func (c *OpenStackClient) CreateVM(cfg model.CreateVMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.opTimeout())
	defer cancel()

	// Fail fast on a missing image before any API call.
	imageRef := strings.TrimSpace(cfg.Template)
	if imageRef == "" {
		imageRef = strings.TrimSpace(c.additional["image"])
	}
	if imageRef == "" {
		return fmt.Errorf("no image given: set the deploy template or the image additional field")
	}

	existing, err := c.findServerByName(ctx, cfg.Name)
	if err != nil && !errors.Is(err, errServerNotFound) {
		return fmt.Errorf("looking up server %q: %w", cfg.Name, err)
	}
	if existing != nil {
		if !cfg.Force {
			slog.Info("server already exists and force=false, resuming it", "cluster", cfg.ClusterName, "name", cfg.Name, "id", existing.ID)
			return c.startServer(ctx, existing)
		}
		if err := c.deleteServerAndVolumes(ctx, existing); err != nil {
			return fmt.Errorf("deleting existing server %q for recreate: %w", cfg.Name, err)
		}
	}

	imageID, err := c.resolveImageID(ctx, imageRef)
	if err != nil {
		return err
	}
	flavorID, err := c.resolveFlavorID(ctx, cfg.CPU, cfg.RAM)
	if err != nil {
		return err
	}
	// Placement: networks and availability zones rotate round-robin
	// across nodes by node number (worker-01→first, 02→second, …).
	nodeIdx := nodeIndexFromName(cfg.Name)
	networkRef := ""
	if len(cfg.Networks) > 0 {
		if list := splitCommaList(cfg.Networks[0].NetworkConfig["network"]); len(list) > 0 {
			networkRef = list[nodeIdx%len(list)]
		}
	}
	if networkRef == "" {
		if list := splitCommaList(c.additional["networks"]); len(list) > 0 {
			networkRef = list[nodeIdx%len(list)]
		}
	}
	networkID, err := c.resolveNetworkID(ctx, networkRef)
	if err != nil {
		return err
	}
	availabilityZone := ""
	if list := splitCommaList(c.additional["availabilityZones"]); len(list) > 0 {
		availabilityZone = list[nodeIdx%len(list)]
	}

	base, err := c.novaBase(ctx)
	if err != nil {
		return err
	}
	serverBody := map[string]any{
		"name":      cfg.Name,
		"imageRef":  imageID,
		"flavorRef": flavorID,
		"networks":  []map[string]any{{"uuid": networkID}},
		"metadata": map[string]string{
			"harbormaster_cluster": cfg.ClusterName,
			"harbormaster_node":    cfg.Name,
		},
	}
	if availabilityZone != "" {
		serverBody["availability_zone"] = availabilityZone
	}
	createBody := map[string]any{"server": serverBody}
	var created struct {
		Server novaServer `json:"server"`
	}
	slog.Info("creating server", "cluster", cfg.ClusterName, "name", cfg.Name, "image", imageID, "flavor", flavorID, "network", networkID)
	if err := c.doJSON(ctx, base, http.MethodPost, "/servers", createBody, &created); err != nil {
		return fmt.Errorf("create server %q: %w", cfg.Name, err)
	}
	srv, err := c.waitServerStatus(ctx, created.Server.ID, "ACTIVE")
	if err != nil {
		return fmt.Errorf("waiting for server %q to become ACTIVE: %w", cfg.Name, err)
	}

	// Data disks: Cinder volumes attached after boot.
	for i, disk := range cfg.Disks {
		if i == 0 {
			continue
		}
		volName := strings.TrimSpace(disk.DiskConfig["volume"])
		if volName == "" {
			volName = fmt.Sprintf("%s-data-%d", cfg.Name, i)
		}
		sizeGB := disk.SizeGB
		if sizeGB <= 0 {
			sizeGB = 10
		}
		volID, verr := c.createVolume(ctx, volName, sizeGB)
		if verr != nil {
			return verr
		}
		device := fmt.Sprintf("/dev/vd%c", 'b'+rune(i-1))
		if aerr := c.serverAction(ctx, srv.ID, "os-extended-volumes:attach", map[string]any{
			"volume_id": volID,
			"device":    device,
		}); aerr != nil {
			return fmt.Errorf("attaching data volume %q to %q: %w", volName, cfg.Name, aerr)
		}
		slog.Info("attached data volume", "server", cfg.Name, "volume", volName, "device", device)
	}
	return nil
}

// createVolume creates a Cinder volume and waits until it is available.
func (c *OpenStackClient) createVolume(ctx context.Context, name string, sizeGB int) (string, error) {
	if err := c.endpoints(ctx); err != nil {
		return "", err
	}
	base := c.serviceURL("cinder")
	var created struct {
		Volume struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"volume"`
	}
	body := map[string]any{"volume": map[string]any{"name": name, "size": sizeGB}}
	if err := c.doJSON(ctx, base, http.MethodPost, "/volumes", body, &created); err != nil {
		return "", fmt.Errorf("create volume %q: %w", name, err)
	}
	id := created.Volume.ID
	for {
		var cur struct {
			Volume struct {
				Status string `json:"status"`
			} `json:"volume"`
		}
		if err := c.doJSON(ctx, base, httpGet, "/volumes/"+url.PathEscape(id), nil, &cur); err != nil {
			return "", fmt.Errorf("polling volume %q: %w", name, err)
		}
		switch cur.Volume.Status {
		case "available":
			return id, nil
		case "error":
			return "", fmt.Errorf("volume %q entered error state", name)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(c.serverPoll()):
		}
	}
}

// deleteServerAndVolumes deletes the server, waits for it to be gone,
// then deletes its attached Cinder volumes.
func (c *OpenStackClient) deleteServerAndVolumes(ctx context.Context, srv *novaServer) error {
	base, err := c.novaBase(ctx)
	if err != nil {
		return err
	}
	var attached []string
	for _, av := range srv.AttachedVolumes {
		attached = append(attached, av.ID)
	}
	if err := c.doJSON(ctx, base, http.MethodDelete, "/servers/"+url.PathEscape(srv.ID), nil, nil); err != nil {
		if !strings.Contains(err.Error(), "HTTP 404") {
			return err
		}
	}
	// Wait until the server is gone (GET starts returning 404).
	for {
		if _, err := c.getServer(ctx, srv.ID); err != nil && strings.Contains(err.Error(), "HTTP 404") {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.serverPoll()):
		}
	}
	if err := c.endpoints(ctx); err == nil {
		cbase := c.serviceURL("cinder")
		for _, volID := range attached {
			if err := c.doJSON(ctx, cbase, http.MethodDelete, "/volumes/"+url.PathEscape(volID), nil, nil); err != nil {
				slog.Warn("deleting attached volume failed", "volume", volID, "error", err)
			}
		}
	}
	return nil
}

func (c *OpenStackClient) DeleteVM(cfg model.DeleteVMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.opTimeout())
	defer cancel()
	srv, err := c.findServerByName(ctx, cfg.Name)
	if errors.Is(err, errServerNotFound) {
		slog.Debug("server not found, skipping deletion", "cluster", cfg.ClusterName, "name", cfg.Name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("looking up server %q: %w", cfg.Name, err)
	}
	if err := c.deleteServerAndVolumes(ctx, srv); err != nil {
		return err
	}
	slog.Info("deleted server", "cluster", cfg.ClusterName, "name", cfg.Name, "id", srv.ID)
	return nil
}

func pickServerIP(srv *novaServer) string {
	var fixed string
	for _, addrs := range srv.Addresses {
		for _, a := range addrs {
			ip := net.ParseIP(a.Addr)
			if ip == nil || ip.To4() == nil {
				continue
			}
			if a.Type == "floating" {
				return a.Addr
			}
			if fixed == "" {
				fixed = a.Addr
			}
		}
	}
	return fixed
}

func (c *OpenStackClient) GetVMIP(cfg model.VMArgs) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.ipTimeout())
	defer cancel()
	for {
		srv, err := c.findServerByName(ctx, cfg.Name)
		if err == nil {
			if ip := pickServerIP(srv); ip != "" {
				return ip, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("timed out waiting for an IP for server %q", cfg.Name)
		case <-time.After(c.pollInterval()):
		}
	}
}

func (c *OpenStackClient) startServer(ctx context.Context, srv *novaServer) error {
	if srv.Status == "ACTIVE" {
		return nil
	}
	if err := c.serverAction(ctx, srv.ID, "os-start", nil); err != nil {
		if strings.Contains(err.Error(), "already") || strings.Contains(err.Error(), "HTTP 409") {
			return nil
		}
		return err
	}
	_, err := c.waitServerStatus(ctx, srv.ID, "ACTIVE")
	return err
}

func (c *OpenStackClient) StartVM(cfg model.VMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.opTimeout())
	defer cancel()
	srv, err := c.findServerByName(ctx, cfg.Name)
	if err != nil {
		return err
	}
	return c.startServer(ctx, srv)
}

func (c *OpenStackClient) StopVM(cfg model.VMArgs) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.opTimeout())
	defer cancel()
	srv, err := c.findServerByName(ctx, cfg.Name)
	if err != nil {
		return err
	}
	if srv.Status == "SHUTOFF" {
		return nil
	}
	if err := c.serverAction(ctx, srv.ID, "os-stop", nil); err != nil {
		return err
	}
	_, err = c.waitServerStatus(ctx, srv.ID, "SHUTOFF")
	return err
}

func (c *OpenStackClient) GetVMPowerState(cfg model.VMArgs) (model.PowerState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.opTimeout())
	defer cancel()
	srv, err := c.findServerByName(ctx, cfg.Name)
	if err != nil {
		return model.PowerStateUnknown, err
	}
	switch srv.Status {
	case "ACTIVE":
		return model.PowerStateOn, nil
	case "SHUTOFF":
		return model.PowerStateOff, nil
	default:
		return model.PowerStateUnknown, nil
	}
}
