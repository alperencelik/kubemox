package proxmox

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	proxmoxv1alpha1 "github.com/alperencelik/kubemox/api/proxmox/v1alpha1"
	"github.com/luthermonson/go-proxmox"
)

const testTaskFailure = "device is already in use"

// newFailingTaskHost answers for a node with VM 100 and a storage "local".
// Every task succeeds, except the ones of the given type.
func newFailingTaskHost(t *testing.T, failingTask string) *ProxmoxClient {
	t.Helper()
	vm := &fakeCT{name: testCTName, status: VirtualMachineRunningState}
	host, failing := &fakeLXCHost{}, &fakeLXCHost{taskExit: testTaskFailure}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch call := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api2/json/nodes/"+lxcTestNode); {
		case call == "GET /qemu":
			writeCTData(w, []any{vm.summary(100)})
		case call == "GET /qemu/100/status/current":
			writeCTData(w, vm.summary(100))
		case call == "GET /qemu/100/config":
			writeCTData(w, map[string]any{})
		case call == "POST /qemu/100/config":
			writeCTData(w, fakeCTUPID("qmconfig", 100))
		case call == "POST /qemu/100/status/stop":
			writeCTData(w, fakeCTUPID("qmstop", 100))
		case call == "POST /qemu/100/status/start":
			writeCTData(w, fakeCTUPID("qmstart", 100))
		case strings.HasPrefix(call, "DELETE /storage/local/content/"):
			writeCTData(w, fakeCTUPID("imgdel", 100))
		case strings.Contains(call, ":"+failingTask+":"):
			failing.ServeHTTP(w, r)
		default:
			host.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client := proxmox.NewClient(srv.URL+"/api2/json",
		proxmox.WithAPIToken("test@pve!t", "secret"),
		proxmox.WithHTTPClient(srv.Client()))
	return &ProxmoxClient{Client: client, nodesCache: make(map[string]NodeCache)}
}

func TestConfigureVirtualMachinePCI_StartTaskFails_ReturnsTaskError(t *testing.T) {
	pc := newFailingTaskHost(t, "qmstart")
	vm := &proxmoxv1alpha1.VirtualMachine{}
	vm.Name = testCTName
	vm.Spec.Name = testCTName
	vm.Spec.NodeName = lxcTestNode
	vm.Spec.VMSpec = &proxmoxv1alpha1.NewVMSpec{
		PciDevices: []proxmoxv1alpha1.PciDevice{{Type: "raw", DeviceID: "0000:01:00.0"}},
	}

	err := pc.configureVirtualMachinePCI(vm)
	var taskErr *TaskError
	if !errors.As(err, &taskErr) || taskErr.ExitStatus != testTaskFailure {
		t.Fatalf("configureVirtualMachinePCI = %v, want a TaskError with %q", err, testTaskFailure)
	}
}

func TestDeleteStorageContent(t *testing.T) {
	spec := &proxmoxv1alpha1.StorageDownloadURLSpec{}
	spec.Node, spec.Storage, spec.Content, spec.Filename = lxcTestNode, "local", "iso", "test.iso"
	if err := newFailingTaskHost(t, "none").DeleteStorageContent(ctx, spec.Storage, spec); err != nil {
		t.Errorf("DeleteStorageContent = %v, want nil", err)
	}
	if err := newFailingTaskHost(t, "imgdel").DeleteStorageContent(ctx, spec.Storage, spec); err == nil {
		t.Error("DeleteStorageContent = nil although the delete task failed, so the finalizer would go and the file stay")
	}
}
