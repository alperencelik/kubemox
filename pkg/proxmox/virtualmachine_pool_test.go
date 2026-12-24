package proxmox

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luthermonson/go-proxmox"

	proxmoxv1alpha1 "github.com/alperencelik/kubemox/api/proxmox/v1alpha1"
)

// Without the pool in the request itself, Proxmox wants permissions on all VMs
// to create one: adding the VM to the pool afterwards would be too late.
func TestCreateVMInPool(t *testing.T) {
	const node = "pve"
	template := &proxmoxv1alpha1.VirtualMachineSpecTemplate{Name: "base"}
	scratch := &proxmoxv1alpha1.NewVMSpec{Cores: 1, Memory: 512}
	for _, tt := range []struct {
		name string
		spec proxmoxv1alpha1.VirtualMachineSpec
		path string
		want any
	}{
		{"clone", proxmoxv1alpha1.VirtualMachineSpec{Template: template, Pool: "test"}, "/qemu/100/clone", "test"},
		{"clone without a pool", proxmoxv1alpha1.VirtualMachineSpec{Template: template}, "/qemu/100/clone", nil},
		{"scratch", proxmoxv1alpha1.VirtualMachineSpec{VMSpec: scratch, Pool: "test"}, "/qemu", "test"},
		{"scratch without a pool", proxmoxv1alpha1.VirtualMachineSpec{VMSpec: scratch}, "/qemu", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var created map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimPrefix(r.URL.Path, "/nodes/"+node)
				switch {
				case r.Method == http.MethodPost && path == tt.path:
					if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
						t.Error(err)
					}
					writeCTData(w, "UPID:"+node+":00000001:00000001:00000001:qmcreate:101:test@pve:")
				case path == "/cluster/status":
					writeCTData(w, []any{})
				case path == "/cluster/nextid":
					writeCTData(w, "101")
				case path == "/qemu":
					writeCTData(w, []any{map[string]any{"vmid": 100, "name": "base"}})
				case path == "/status", path == "/qemu/100/status/current", path == "/qemu/100/config":
					writeCTData(w, map[string]any{"vmid": 100})
				case strings.HasPrefix(path, "/tasks/"):
					writeCTData(w, map[string]any{"status": "stopped", "exitstatus": "OK"})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			pc := &ProxmoxClient{
				Client:     proxmox.NewClient(srv.URL, proxmox.WithAPIToken("test@pve!t", "secret")),
				nodesCache: make(map[string]NodeCache),
			}
			vm := &proxmoxv1alpha1.VirtualMachine{Spec: tt.spec}
			vm.Name, vm.Spec.Name, vm.Spec.NodeName = "new", "new", node

			create := pc.CreateVMFromScratch
			if tt.spec.Template != nil {
				create = pc.CreateVMFromTemplate
			}
			if err := create(vm); err != nil {
				t.Fatal(err)
			}
			if created == nil || created["pool"] != tt.want {
				t.Errorf("Proxmox was asked for %v, want the pool %v", created, tt.want)
			}
		})
	}
}
