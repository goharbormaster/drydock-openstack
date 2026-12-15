package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

// fakeOpenStack is a minimal in-memory Keystone/Nova/Neutron/Glance/Cinder.
type fakeOpenStack struct {
	mu         sync.Mutex
	servers    map[string]*fakeServer
	volumes    map[string]bool
	nextVol    int
	buildPoll  map[string]int
	lastCreate map[string]any
	creates    []map[string]any
}

type fakeServer struct {
	id        string
	name      string
	status    string
	addresses map[string][]map[string]string
	attached  []string
}

var _ = fmt.Sprint()

func newFakeOpenStack() *fakeOpenStack {
	return &fakeOpenStack{
		servers:   map[string]*fakeServer{},
		volumes:   map[string]bool{},
		buildPoll: map[string]int{},
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeOpenStack) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := r.URL.Path

		// Keystone token issue (no auth header required).
		if path == "/v3/auth/tokens" && r.Method == http.MethodPost {
			var body struct {
				Auth struct {
					Identity struct {
						Password struct {
							User struct {
								Password string `json:"password"`
							} `json:"user"`
						} `json:"password"`
					} `json:"identity"`
				} `json:"auth"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			if body.Auth.Identity.Password.User.Password != "pw" {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": "bad credentials"}})
				return
			}
			base := "http://" + r.Host
			w.Header().Set("X-Subject-Token", "tok-123")
			writeJSON(w, http.StatusCreated, map[string]any{
				"token": map[string]any{
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					"catalog": []map[string]any{
						{"type": "compute", "endpoints": []map[string]any{{"interface": "public", "region": "RegionOne", "url": base + "/nova/v2.1"}}},
						{"type": "network", "endpoints": []map[string]any{{"interface": "public", "region": "RegionOne", "url": base + "/neutron/v2.0"}}},
						{"type": "image", "endpoints": []map[string]any{{"interface": "public", "region": "RegionOne", "url": base + "/glance/v2"}}},
						{"type": "volumev3", "endpoints": []map[string]any{{"interface": "public", "region": "RegionOne", "url": base + "/cinder/v3"}}},
					},
				},
			})
			return
		}

		if r.Header.Get("X-Auth-Token") != "tok-123" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": "token expired"}})
			return
		}

		switch {
		case path == "/nova/v2.1/flavors/detail" && r.Method == http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]any{"flavors": []map[string]any{
				{"id": "flavor-small", "name": "m1.small", "vcpus": 1, "ram": 2048},
				{"id": "flavor-large", "name": "m1.large", "vcpus": 2, "ram": 4096},
			}})
		case path == "/nova/v2.1/servers" && r.Method == http.MethodPost:
			var req struct {
				Server map[string]any `json:"server"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &req)
			f.lastCreate = req.Server
			f.creates = append(f.creates, req.Server)
			id := "srv-" + req.Server["name"].(string)
			srv := &fakeServer{
				id:     id,
				name:   req.Server["name"].(string),
				status: "ACTIVE",
				addresses: map[string][]map[string]string{
					"private": {{"addr": "10.0.0.42", "OS-EXT-IPS:type": "fixed"}},
				},
			}
			f.servers[id] = srv
			writeJSON(w, http.StatusAccepted, map[string]any{"server": map[string]any{"id": id, "name": srv.name, "status": "BUILD"}})
		case strings.HasPrefix(path, "/nova/v2.1/servers/detail"):
			name := r.URL.Query().Get("name")
			var list []map[string]any
			for _, s := range f.servers {
				if s.name == name {
					list = append(list, map[string]any{"id": s.id, "name": s.name, "status": s.status, "addresses": s.addresses, "os-extended-volumes:volumes_attached": attachedList(s.attached)})
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"servers": list})
		case strings.HasPrefix(path, "/nova/v2.1/servers/") && r.Method == http.MethodGet:
			id := strings.TrimPrefix(path, "/nova/v2.1/servers/")
			s, ok := f.servers[id]
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "Instance not found"}})
				return
			}
			// First poll after create reports BUILD, then ACTIVE.
			f.buildPoll[id]++
			status := s.status
			if f.buildPoll[id] == 1 && status == "ACTIVE" {
				status = "BUILD"
			}
			writeJSON(w, http.StatusOK, map[string]any{"server": map[string]any{
				"id": s.id, "name": s.name, "status": status, "addresses": s.addresses,
				"os-extended-volumes:volumes_attached": attachedList(s.attached),
			}})
		case strings.HasPrefix(path, "/nova/v2.1/servers/") && r.Method == http.MethodPost:
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/nova/v2.1/servers/"), "/action")
			s, ok := f.servers[id]
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "Instance not found"}})
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var action map[string]json.RawMessage
			_ = json.Unmarshal(raw, &action)
			for key, val := range action {
				switch key {
				case "os-start":
					s.status = "ACTIVE"
				case "os-stop":
					s.status = "SHUTOFF"
				case "os-extended-volumes:attach":
					var att struct {
						VolumeID string `json:"volume_id"`
					}
					_ = json.Unmarshal(val, &att)
					s.attached = append(s.attached, att.VolumeID)
				}
			}
			w.WriteHeader(http.StatusAccepted)
		case strings.HasPrefix(path, "/nova/v2.1/servers/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(path, "/nova/v2.1/servers/")
			delete(f.servers, id)
			w.WriteHeader(http.StatusNoContent)
		case path == "/neutron/v2.0/networks" && r.Method == http.MethodGet:
			ids := map[string]string{"private": "net-1", "net-a": "net-a-id", "net-b": "net-b-id"}
			if id, ok := ids[r.URL.Query().Get("name")]; ok {
				writeJSON(w, http.StatusOK, map[string]any{"networks": []map[string]any{{"id": id, "name": r.URL.Query().Get("name")}}})
			} else {
				writeJSON(w, http.StatusOK, map[string]any{"networks": []map[string]any{}})
			}
		case path == "/glance/v2/images" && r.Method == http.MethodGet:
			if r.URL.Query().Get("name") == "ubuntu" {
				writeJSON(w, http.StatusOK, map[string]any{"images": []map[string]any{{"id": "img-1", "name": "ubuntu", "status": "active"}}})
			} else {
				writeJSON(w, http.StatusOK, map[string]any{"images": []map[string]any{}})
			}
		case path == "/cinder/v3/volumes" && r.Method == http.MethodPost:
			f.nextVol++
			id := fmt.Sprintf("vol-%d", f.nextVol)
			f.volumes[id] = true
			writeJSON(w, http.StatusCreated, map[string]any{"volume": map[string]any{"id": id, "status": "creating"}})
		case strings.HasPrefix(path, "/cinder/v3/volumes/") && r.Method == http.MethodGet:
			id := strings.TrimPrefix(path, "/cinder/v3/volumes/")
			if !f.volumes[id] {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "volume not found"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"volume": map[string]any{"id": id, "status": "available"}})
		case strings.HasPrefix(path, "/cinder/v3/volumes/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(path, "/cinder/v3/volumes/")
			delete(f.volumes, id)
			w.WriteHeader(http.StatusAccepted)
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "fake: unhandled " + r.Method + " " + path}})
		}
	})
}

func attachedList(ids []string) []map[string]any {
	out := []map[string]any{}
	for _, id := range ids {
		out = append(out, map[string]any{"id": id})
	}
	return out
}

func newTestClient(t *testing.T, ts *httptest.Server) *OpenStackClient {
	t.Helper()
	c := &OpenStackClient{}
	if err := c.Init(model.PluginConfig{
		Conn: map[string]string{
			"authURL":  ts.URL + "/v3",
			"username": "admin",
			"password": "pw",
			"region":   "RegionOne",
		},
		Additional: map[string]string{"networks": "private"},
	}); err != nil {
		t.Fatal(err)
	}
	c.serverPollInterval = time.Millisecond
	c.ipPollInterval = time.Millisecond
	return c
}

func TestOpenStackCreateIPPowerDelete(t *testing.T) {
	fake := newFakeOpenStack()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	c := newTestClient(t, ts)

	create := model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: "demo", Name: "demo-worker-01.k8s.local"},
		CPU:      2,
		RAM:      4096,
		Template: "ubuntu",
		Disks:    []model.Disk{{SizeGB: 20}, {SizeGB: 10}},
	}
	if err := c.CreateVM(create); err != nil {
		t.Fatal(err)
	}
	// Resolved IDs: smallest fitting flavor (m1.large), Glance image, Neutron network.
	if fake.lastCreate["flavorRef"] != "flavor-large" {
		t.Fatalf("flavorRef = %v, want flavor-large", fake.lastCreate["flavorRef"])
	}
	if fake.lastCreate["imageRef"] != "img-1" {
		t.Fatalf("imageRef = %v, want img-1", fake.lastCreate["imageRef"])
	}
	nets, _ := fake.lastCreate["networks"].([]any)
	if len(nets) != 1 {
		t.Fatalf("networks = %v, want one network", fake.lastCreate["networks"])
	}
	// Data volume created + attached.
	if len(fake.volumes) != 1 {
		t.Fatalf("volumes = %v, want one data volume", fake.volumes)
	}
	srv := fake.servers["srv-demo-worker-01.k8s.local"]
	if srv == nil || len(srv.attached) != 1 {
		t.Fatalf("server attachments = %+v", srv)
	}
	if st, _ := c.GetVMPowerState(create.VMArgs); st != model.PowerStateOn {
		t.Fatalf("power = %q, want on", st)
	}
	ip, err := c.GetVMIP(create.VMArgs)
	if err != nil || ip != "10.0.0.42" {
		t.Fatalf("GetVMIP = %q, %v", ip, err)
	}

	// Resume path (exists, force=false).
	if err := c.CreateVM(create); err != nil {
		t.Fatalf("resume CreateVM: %v", err)
	}

	// Stop/start cycle.
	if err := c.StopVM(create.VMArgs); err != nil {
		t.Fatal(err)
	}
	if st, _ := c.GetVMPowerState(create.VMArgs); st != model.PowerStateOff {
		t.Fatalf("after stop power = %q, want off", st)
	}
	if err := c.StartVM(create.VMArgs); err != nil {
		t.Fatal(err)
	}
	if st, _ := c.GetVMPowerState(create.VMArgs); st != model.PowerStateOn {
		t.Fatalf("after start power = %q, want on", st)
	}

	if err := c.DeleteVM(model.DeleteVMArgs{VMArgs: create.VMArgs}); err != nil {
		t.Fatal(err)
	}
	if len(fake.servers) != 0 {
		t.Fatalf("servers left after delete: %v", fake.servers)
	}
	if len(fake.volumes) != 0 {
		t.Fatalf("volumes left after delete: %v", fake.volumes)
	}
}

func TestOpenStackMissingImagePropagates(t *testing.T) {
	fake := newFakeOpenStack()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	c := newTestClient(t, ts)
	err := c.CreateVM(model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: "demo", Name: "demo-worker-01.k8s.local"},
		CPU:      1,
		RAM:      1024,
		Template: "no-such-image",
	})
	if err == nil || !strings.Contains(err.Error(), "not found in Glance") {
		t.Fatalf("CreateVM err = %v, want Glance not-found", err)
	}
}

func TestOpenStackAuthFailure(t *testing.T) {
	fake := newFakeOpenStack()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	c := &OpenStackClient{}
	if err := c.Init(model.PluginConfig{
		Conn: map[string]string{"authURL": ts.URL + "/v3", "username": "admin", "password": "wrong"},
	}); err != nil {
		t.Fatal(err)
	}
	c.serverPollInterval = time.Millisecond
	err := c.CreateVM(model.CreateVMArgs{
		VMArgs:   model.VMArgs{ClusterName: "demo", Name: "demo-worker-01.k8s.local"},
		CPU:      1,
		RAM:      1024,
		Template: "ubuntu",
	})
	if err == nil || !strings.Contains(err.Error(), "keystone auth") {
		t.Fatalf("CreateVM err = %v, want keystone auth failure", err)
	}
}

// Networks and availability zones rotate round-robin across nodes.
func TestOpenStackMultiNetworkAZRotation(t *testing.T) {
	fake := newFakeOpenStack()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	c := newTestClient(t, ts)
	c.additional["networks"] = "net-a, net-b"
	c.additional["availabilityZones"] = "az1, az2"

	names := []string{"demo-worker-01.k8s.local", "demo-worker-02.k8s.local", "demo-worker-03.k8s.local"}
	for _, name := range names {
		create := model.CreateVMArgs{
			VMArgs:   model.VMArgs{ClusterName: "demo", Name: name},
			CPU:      1,
			RAM:      2048,
			Template: "ubuntu",
		}
		if err := c.CreateVM(create); err != nil {
			t.Fatalf("CreateVM %s: %v", name, err)
		}
	}
	if len(fake.creates) != 3 {
		t.Fatalf("creates = %d, want 3", len(fake.creates))
	}
	wantAZ := []string{"az1", "az2", "az1"}
	wantNet := []string{"net-a-id", "net-b-id", "net-a-id"}
	for i, srv := range fake.creates {
		if srv["availability_zone"] != wantAZ[i] {
			t.Errorf("create %d availability_zone = %v, want %s", i, srv["availability_zone"], wantAZ[i])
		}
		nets, _ := srv["networks"].([]any)
		if len(nets) != 1 {
			t.Fatalf("create %d networks = %v", i, srv["networks"])
		}
		net0, _ := nets[0].(map[string]any)
		if net0["uuid"] != wantNet[i] {
			t.Errorf("create %d network uuid = %v, want %s", i, net0["uuid"], wantNet[i])
		}
	}
}

func TestOpenStackNoImageError(t *testing.T) {
	c := &OpenStackClient{}
	if err := c.Init(model.PluginConfig{
		Conn: map[string]string{"authURL": "https://127.0.0.1:5000/v3", "username": "u", "password": "p"},
	}); err != nil {
		t.Fatal(err)
	}
	err := c.CreateVM(model.CreateVMArgs{
		VMArgs: model.VMArgs{ClusterName: "demo", Name: "demo-worker-01.k8s.local"},
		CPU:    1,
		RAM:    1024,
	})
	if err == nil || !strings.Contains(err.Error(), "no image given") {
		t.Fatalf("CreateVM err = %v, want no-image error", err)
	}
}
