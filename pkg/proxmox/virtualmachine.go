package proxmox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"

	proxmoxv1alpha1 "github.com/alperencelik/kubemox/api/proxmox/v1alpha1"
	"github.com/alperencelik/kubemox/pkg/utils"
	"github.com/google/go-cmp/cmp"
	proxmox "github.com/luthermonson/go-proxmox"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type VirtualMachineComparison struct {
	Sockets  int `json:"sockets"`
	Cores    int `json:"cores"`
	Memory   int `json:"memory"`
	Networks []proxmoxv1alpha1.VirtualMachineNetwork
	Disks    []proxmoxv1alpha1.VirtualMachineDisk
}

var mutex = &sync.Mutex{}

// 10 is the secret number here :)
// It's pretty much the max concurrent VM creations from the same template
var createVMSemaphore = make(chan struct{}, 10)

const (
	// The tag that will be added to VMs in Proxmox cluster
	VirtualMachineRunningState = "running"
	VirtualMachineStoppedState = "stopped"
	VirtualMachineTemplateType = "template"
	VirtualMachineScratchType  = "scratch"
	virtualMachineCPUOption    = "cores"
	virtualMachineSocketOption = "sockets"
	virtualMachineMemoryOption = "memory"
	// The timeout for qemu-agent to start in seconds
	AgentTimeoutSeconds = 10
	// The timeouts for VirtualMachine operations
	// Timeout = operationTimesNum * operationSteps
	virtualMachineCreateTimesNum  = 15
	virtualMachineCreateSteps     = 10
	virtualMachineStartTimesNum   = 10
	virtualMachineStartSteps      = 3
	virtualMachineStopTimesNum    = 10
	virtualMachineStopSteps       = 3
	virtualMachineRestartTimesNum = 10
	virtualMachineRestartSteps    = 3
	virtualMachineUpdateTimesNum  = 10
	virtualMachineUpdateSteps     = 3
	virtualMachineDeleteTimesNum  = 10
	virtualMachineDeleteSteps     = 3
	// The network name
	netStr = "net"
	// Placeholder when QEMU agent data is unavailable or the VM does not exist yet
	virtualMachineStatusNilPlaceholder = "nil"
)

var (
	virtualMachineTag         string
	virtualMachineTemplateTag string
	EnableProxmoxTaskLogs     bool
)

func init() {
	virtualMachineTag = os.Getenv("VIRTUAL_MACHINE_TAG")
	if virtualMachineTag == "" {
		virtualMachineTag = "kubemox"
	}
	virtualMachineTemplateTag = os.Getenv("VIRTUAL_MACHINE_TEMPLATE_TAG")
	if virtualMachineTemplateTag == "" {
		virtualMachineTemplateTag = "kubemox-template"
	}
	if os.Getenv("ENABLE_PROXMOX_TASK_LOG") == "true" {
		EnableProxmoxTaskLogs = true
	}
}

func (pc *ProxmoxClient) CreateVMFromTemplate(vm *proxmoxv1alpha1.VirtualMachine) error {
	// Acquire semaphore to limit concurrent VM creation
	createVMSemaphore <- struct{}{}
	defer func() { <-createVMSemaphore }()

	nodeName := vm.Spec.NodeName
	templateVMName := vm.Spec.Template.Name
	templateVM, err := pc.getVirtualMachine(templateVMName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting template VM")
		// If template VM doesn't exist, return the error as unrecoverable
		// Add prefix to the error message
		modifiedErr := fmt.Sprintf("Template VirtualMachine %s not found: %s", templateVMName, err.Error())
		return &NotFoundError{Message: modifiedErr}
	}
	var CloneOptions proxmox.VirtualMachineCloneOptions
	// A linked clone lives on the template's storage by definition, so no
	// storage is passed here in either mode.
	CloneOptions.Full = proxmox.IntOrBool(vm.Spec.CloneMode.IsFullClone())
	CloneOptions.Name = vm.Name
	CloneOptions.Target = nodeName
	log.Log.Info(fmt.Sprintf("Creating VM from template: %s", templateVMName))
	// Make sure that not two VMs are created at the exact time
	mutex.Lock()
	newID, task, err := templateVM.Clone(ctx, &CloneOptions)
	mutex.Unlock()
	if err != nil {
		log.Log.Error(err, "Error creating VM")
		return err
	}
	log.Log.Info(fmt.Sprintf("New VM %s has been creating with ID: %d", vm.Name, newID))
	// TODO: Implement a better way to watch the tasks.
	if EnableProxmoxTaskLogs {
		logChan, err := task.Watch(ctx, 0)
		if err != nil {
			return err
		}
		for logEntry := range logChan {
			log.Log.Info(fmt.Sprintf("Virtual Machine %s, creation process: %s", vm.Name, logEntry))
		}
	}

	// TODO: Switch to task Status
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx,
		virtualMachineCreateTimesNum, virtualMachineCreateSteps)
	if !taskStatus {
		// Return the task.ExitStatus as error
		return &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Can't stop VM")
		return taskErr
	}
	// Cache the new VM ID
	pc.setCachedVMID(nodeName, vm.Name, newID)
	return nil
}

func (pc *ProxmoxClient) getVMID(vmName, nodeName string) (int, error) {
	// Get node
	node, err := pc.getNode(ctx, nodeName)
	if err != nil {
		return 0, err
	}
	// If it's in the cache, return it directly
	pc.vmIDMutex.RLock()
	if vmID, exists := pc.nodesCache[nodeName].vms[vmName]; exists {
		pc.vmIDMutex.RUnlock()
		return vmID, nil
	}
	pc.vmIDMutex.RUnlock()
	// Not in cache, fetch from API
	vmList, err := node.VirtualMachines(ctx)
	if err != nil {
		return 0, err
	}
	for _, vm := range vmList {
		if strings.EqualFold(vm.Name, vmName) {
			vmID := int(vm.VMID)
			// Store in cache
			pc.setCachedVMID(nodeName, vmName, vmID)
			return vmID, nil
		}
	}
	return 0, nil
}

func (pc *ProxmoxClient) CheckVM(vmName, nodeName string) (bool, error) {
	// Check if VM exists
	node, err := pc.getNode(ctx, nodeName)
	if err != nil {
		return false, err
	}
	// Check cache first
	pc.vmIDMutex.RLock()
	if _, exists := pc.nodesCache[nodeName].vms[vmName]; exists {
		pc.vmIDMutex.RUnlock()
		return true, nil
	}
	pc.vmIDMutex.RUnlock()
	// If not in cache, fetch from API
	vmList, err := node.VirtualMachines(ctx)
	if err != nil {
		return false, err
	}
	for _, vm := range vmList {
		// if vm.Name == vmName {
		if strings.EqualFold(vm.Name, vmName) {
			// Cache the VM ID while we're at it
			pc.setCachedVMID(nodeName, vm.Name, int(vm.VMID))
			return true, nil
		}
	}
	return false, nil
}

// VMIDsByName returns the VMIDs of every QEMU guest on nodeName named vmName,
// templates included and compared case-insensitively, the way getVMID matches.
func (pc *ProxmoxClient) VMIDsByName(ctx context.Context, vmName, nodeName string) ([]uint64, error) {
	node, err := pc.getNode(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	vmList, err := node.VirtualMachines(ctx)
	if err != nil {
		return nil, err
	}
	var ids []uint64
	for _, vm := range vmList {
		if strings.EqualFold(vm.Name, vmName) {
			ids = append(ids, uint64(vm.VMID))
		}
	}
	return ids, nil
}

// ContainerIDsByName returns the VMIDs of every container on nodeName named
// containerName exactly, the way GetContainerID matches.
func (pc *ProxmoxClient) ContainerIDsByName(ctx context.Context, containerName, nodeName string) ([]uint64, error) {
	node, err := pc.getNode(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	containers, err := node.Containers(ctx)
	if err != nil {
		return nil, err
	}
	var ids []uint64
	for _, ct := range containers {
		if ct.Name == containerName {
			ids = append(ids, uint64(ct.VMID))
		}
	}
	return ids, nil
}

func (pc *ProxmoxClient) GetVMIPv4Address(vmName, nodeName string) string {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM")
		return ""
	}
	// Get VM IP
	VirtualMachineIfaces, err := VirtualMachine.AgentGetNetworkIFaces(ctx)
	if err != nil {
		// Agent may stop between the readiness check and this call (VM shutting down/deleting)
		log.Log.V(1).Info("Unable to get VM IP, guest agent may not be running", "vm", vmName, "error", err)
		return ""
	}
	for _, iface := range VirtualMachineIfaces {
		for _, ip := range iface.IPAddresses {
			if ip.IPAddressType == "ipv4" {
				return ip.IPAddress
			}
		}
	}
	return ""
}

func (pc *ProxmoxClient) GetOSInfo(vmName, nodeName string) string {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM")
		return ""
	}
	// Get VM OS
	VirtualMachineOS, err := VirtualMachine.AgentOsInfo(ctx)
	if err != nil {
		// Agent may stop between the readiness check and this call (VM shutting down/deleting)
		log.Log.V(1).Info("Unable to get VM OS info, guest agent may not be running", "vm", vmName, "error", err)
		return ""
	}
	// Check either the OS name or pretty name is empty
	switch {
	case VirtualMachineOS.Name == "" && VirtualMachineOS.PrettyName == "":
		return VirtualMachineOS.KernelRelease
	case VirtualMachineOS.PrettyName == "":
		return VirtualMachineOS.Name
	default:
		return VirtualMachineOS.PrettyName
	}
}

func (pc *ProxmoxClient) GetVMUptime(vmName, nodeName string) string {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM")
	}
	// Get VM Uptime as seconds
	VirtualMachineUptime := int(VirtualMachine.Uptime)
	// Convert seconds to format like 1d 2h 3m 4s
	uptime := utils.FormatUptime(VirtualMachineUptime)
	return uptime
}

func (pc *ProxmoxClient) DeleteVM(vmName, nodeName string) error {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		// No need to log the error here
		// log.Log.Error(err, "Error getting VM")
		// Make the error as not found error to complete the deletion
		return &NotFoundError{Message: err.Error()}
	}
	// Ping to get latest status
	err = VirtualMachine.Ping(ctx)
	if err != nil {
		return err
	}
	vmStatus := VirtualMachine.Status
	// Stop VM if it's running
	if vmStatus == VirtualMachineRunningState {
		stopTask, stopErr := VirtualMachine.Stop(ctx)
		if stopErr != nil {
			log.Log.Error(stopErr, "Can't stop VM")
			return &TaskError{ExitStatus: stopTask.ExitStatus}
		}
		taskStatus, taskCompleted, taskErr := stopTask.WaitForCompleteStatus(ctx,
			virtualMachineStopTimesNum, virtualMachineStopSteps)
		if !taskStatus {
			// Return the task.ExitStatus as error
			return &TaskError{ExitStatus: stopTask.ExitStatus}
		}
		if !taskCompleted {
			log.Log.Error(taskErr, "Can't stop VM")
			return taskErr
		}
	}
	// Delete VM
	task, err := VirtualMachine.Delete(ctx, nil)
	if err != nil {
		return err
	}
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx,
		virtualMachineDeleteTimesNum, virtualMachineDeleteSteps)
	if !taskStatus {
		// Return the task.ExitStatus as error
		return &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Can't delete VM")
		return taskErr
	}
	// Invalidate cache entry for this VM
	pc.vmIDMutex.Lock()
	delete(pc.nodesCache[nodeName].vms, vmName)
	delete(pc.nodesCache[nodeName].vmObjs, int(VirtualMachine.VMID))
	pc.vmIDMutex.Unlock()

	return nil
}

func (pc *ProxmoxClient) StartVM(vmName, nodeName string) (bool, error) {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		return false, err
	}
	// TODO: Main problem here is that if the cache is stale, the status will be stale as well
	// and the operator will try to start an already running VM.
	//
	// Update VM status by pinging to get latest status
	err = VirtualMachine.Ping(ctx)
	if err != nil {
		return false, err
	}
	// Check if VM is already running
	if VirtualMachine.Status == VirtualMachineRunningState {
		return true, nil
	}
	// Start VM
	task, err := VirtualMachine.Start(ctx)
	if err != nil {
		return false, err
	}
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx,
		virtualMachineStartTimesNum, virtualMachineStartSteps)
	if !taskStatus {
		// Return the taks.ExitStatus as error
		return false, &TaskError{ExitStatus: task.ExitStatus}
	}
	if taskCompleted {
		return true, taskErr
	} else {
		return false, taskErr
	}
}

func (pc *ProxmoxClient) RestartVM(vmName, nodeName string) (*proxmox.Task, error) {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM to restart")
		return nil, err
	}
	// Restart VM
	task, err := VirtualMachine.Reboot(ctx)
	if err != nil {
		return nil, err
	}
	return task, nil
}

func (pc *ProxmoxClient) StopVM(vmName, nodeName string) error {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM to stop")
		return err
	}
	// Stop VM
	task, err := VirtualMachine.Stop(ctx)
	if err != nil {
		return err
	}

	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx,
		virtualMachineStopTimesNum, virtualMachineStopSteps)
	if !taskStatus {
		// Return the taks.ExitStatus as error
		return &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Can't stop VM")
		return taskErr
	} else {
		return taskErr
	}
}

func (pc *ProxmoxClient) GetVMState(vmName, nodeName string) (state string, err error) {
	// Gets the VMstate from Proxmox API
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		return "unknown", err
	}
	switch VirtualMachine.Status {
	case VirtualMachineRunningState:
		return VirtualMachineRunningState, nil
	case VirtualMachineStoppedState:
		return VirtualMachineStoppedState, nil
	default:
		return "unknown", err
	}
}

func (pc *ProxmoxClient) AgentIsRunning(vmName, nodeName string) (bool, error) {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for agent check")
		return false, err
	}
	// If VM is not running, return false directly
	if VirtualMachine.Status != VirtualMachineRunningState {
		return false, nil
	}
	err = VirtualMachine.WaitForAgent(ctx, AgentTimeoutSeconds)
	if err != nil {
		if errors.Is(err, proxmox.ErrTimeout) {
			return false, nil
		}
		return false, err
	} else {
		return true, nil
	}
}

func (pc *ProxmoxClient) CreateVMFromScratch(vm *proxmoxv1alpha1.VirtualMachine) error {
	nodeName := vm.Spec.NodeName
	node, err := pc.getNode(ctx, nodeName)
	if err != nil {
		return err
	}
	VMOptions := scratchCreateOptions(vm)
	// Make sure that not two VMs are created at the exact time
	var vmID int
	var task *proxmox.Task
	func() {
		mutex.Lock()
		defer mutex.Unlock()
		// Get next VMID
		vmID, err = getNextVMID(pc.Client)
		if err != nil {
			log.Log.Error(err, "Error getting next VMID")
			return
		}
		// Create VM
		task, err = node.NewVirtualMachine(ctx, vmID, VMOptions...)
		if err != nil {
			log.Log.Error(err, "Error creating VM")
		}
	}()
	if err != nil {
		return err
	}
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx, 10, 10)
	if !taskStatus {
		// Return the task.ExitStatus as an error
		return &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		return taskErr
	}
	// Cache the new VM ID
	pc.setCachedVMID(nodeName, vm.Spec.Name, vmID)
	return nil
}

func CheckVMType(vm *proxmoxv1alpha1.VirtualMachine) string {
	var VMType string
	switch {
	case !reflect.ValueOf(vm.Spec.Template).IsZero():
		VMType = VirtualMachineTemplateType
	case !reflect.ValueOf(vm.Spec.VMSpec).IsZero():
		VMType = VirtualMachineScratchType
	case !reflect.ValueOf(vm.Spec.Template).IsZero() && !reflect.ValueOf(vm.Spec.VMSpec).IsZero():
		VMType = "faulty"
	default:
		VMType = "undefined"
	}
	return VMType
}

func (pc *ProxmoxClient) UpdateVMStatus(vmName, nodeName string) (*proxmoxv1alpha1.QEMUStatus, error) {
	var VirtualMachineIP string
	var VirtualMachineOS string
	var VirtualmachineStatus *proxmoxv1alpha1.QEMUStatus
	// Get VM status
	// Check if VM is already created
	vmExists, err := pc.CheckVM(vmName, nodeName)
	if err != nil {
		return nil, err
	}
	if vmExists {
		// Get VMID
		VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
		if err != nil {
			return nil, err
		}
		agentRunning, err := pc.AgentIsRunning(vmName, nodeName)
		if err != nil {
			log.Log.Error(err, "Error checking if agent is running")
			return nil, err
		}
		if agentRunning {
			VirtualMachineIP = pc.GetVMIPv4Address(vmName, nodeName)
			VirtualMachineOS = pc.GetOSInfo(vmName, nodeName)
		} else {
			VirtualMachineIP = virtualMachineStatusNilPlaceholder
			VirtualMachineOS = virtualMachineStatusNilPlaceholder
		}
		VirtualmachineStatus = &proxmoxv1alpha1.QEMUStatus{
			State:     VirtualMachine.Status,
			ID:        int(VirtualMachine.VMID),
			Node:      VirtualMachine.Node,
			Uptime:    pc.GetVMUptime(vmName, nodeName),
			IPAddress: VirtualMachineIP,
			OSInfo:    VirtualMachineOS,
		}
		return VirtualmachineStatus, nil
	} else {
		VirtualmachineStatus = &proxmoxv1alpha1.QEMUStatus{
			State:     virtualMachineStatusNilPlaceholder,
			ID:        0,
			Node:      virtualMachineStatusNilPlaceholder,
			Uptime:    virtualMachineStatusNilPlaceholder,
			IPAddress: virtualMachineStatusNilPlaceholder,
			OSInfo:    virtualMachineStatusNilPlaceholder,
		}
		return VirtualmachineStatus, nil
	}
}

func (pc *ProxmoxClient) UpdateVM(vm *proxmoxv1alpha1.VirtualMachine) (bool, error) {
	vmName := vm.Spec.Name
	nodeName := vm.Spec.NodeName
	updateStatus := false
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM")
		return false, err
	}
	// Update VM
	desiredCores := GetCores(vm)
	desiredMemory := GetMemory(vm)
	VirtualMachineMem := VirtualMachine.MaxMem / 1024 / 1024 // As MB

	cpuOption := proxmox.VirtualMachineOption{
		Name:  virtualMachineCPUOption,
		Value: desiredCores,
	}
	memoryOption := proxmox.VirtualMachineOption{
		Name:  virtualMachineMemoryOption,
		Value: desiredMemory,
	}

	if VirtualMachine.CPUs != desiredCores || VirtualMachineMem != uint64(desiredMemory) {
		var task *proxmox.Task
		task, err = VirtualMachine.Config(ctx, cpuOption, memoryOption)
		if err != nil {
			log.Log.Error(err, "Can't update VM")
			return false, err
		}

		taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx,
			virtualMachineUpdateTimesNum, virtualMachineUpdateSteps)
		if !taskStatus {
			// Return the taks.ExitStatus as error
			return false, &TaskError{ExitStatus: task.ExitStatus}
		}
		if !taskCompleted {
			return false, taskErr
		}
		// After config update, restart VM
		if VirtualMachine.Status != VirtualMachineRunningState {
			// If the machine is not running then return
			return true, nil
		}

		task, err = pc.RestartVM(vmName, nodeName)
		if err != nil {
			return false, err
		}
		taskStatus, taskCompleted, taskErr = task.WaitForCompleteStatus(ctx,
			virtualMachineRestartTimesNum, virtualMachineRestartSteps)
		if !taskStatus {
			// Return the taks.ExitStatus as error
			return false, &TaskError{ExitStatus: task.ExitStatus}
		}
		if !taskCompleted {
			log.Log.Error(taskErr, "Can't restart VM")
			return false, taskErr
		} else {
			updateStatus = true
		}
	}
	return updateStatus, nil
}

func (pc *ProxmoxClient) CreateVMSnapshot(vmName, nodeName, snapshotName string) (statusCode int, err error) {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for snapshot creation")
		return 1, err
	}
	// Create snapshot
	task, err := VirtualMachine.NewSnapshot(ctx, snapshotName)
	if err != nil {
		return 1, err
	}
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx, 3, 10)
	if !taskStatus {
		// Return the task.ExitStatus as error
		return 1, &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Can't create snapshot for the VirtualMachine %s", vmName)
		return 1, taskErr
	}
	return 0, nil
}

func (pc *ProxmoxClient) GetVMSnapshots(vmName, nodeName string) ([]string, error) {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		return nil, err
	}
	snapshots, err := VirtualMachine.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	snapshotNames := make([]string, 0, len(snapshots))
	for _, snapshot := range snapshots {
		snapshotNames = append(snapshotNames, snapshot.Name)
	}
	return snapshotNames, nil
}

func (pc *ProxmoxClient) RemoveVirtualMachineTag(vmName, nodeName, tag string) error {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for removing tag")
	}
	removeTagTask, err := VirtualMachine.RemoveTag(ctx, tag)
	if err != nil {
		return err
	}
	taskStatus, taskCompleted, taskErr := removeTagTask.WaitForCompleteStatus(ctx, 5, 3)
	if !taskStatus {
		// Return the task.ExitStatus as error
		return &TaskError{ExitStatus: removeTagTask.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Error removing tag from VirtualMachine")
		return taskErr
	}
	return nil
}

// EnsureVMTag checks if the VM has the operator tag and adds it if missing.
func (pc *ProxmoxClient) EnsureVMTag(vmName, nodeName string) error {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		return err
	}
	addTagTask, err := VirtualMachine.AddTag(ctx, virtualMachineTag)
	if err != nil {
		if proxmox.IsErrNoop(err) {
			return nil
		}
		return err
	}
	taskStatus, taskCompleted, taskErr := addTagTask.WaitForCompleteStatus(ctx, 3, 5)
	if !taskStatus {
		return &TaskError{ExitStatus: addTagTask.ExitStatus}
	}
	if !taskCompleted {
		return taskErr
	}
	return nil
}

func (pc *ProxmoxClient) GetNetworkConfiguration(vm *proxmoxv1alpha1.VirtualMachine) (map[string]string, error) {
	VirtualMachine, err := pc.getVirtualMachine(vm.Name, vm.Spec.NodeName)
	if err != nil {
		return make(map[string]string), err
	}
	// Get all networks of VM
	return VirtualMachine.VirtualMachineConfig.Nets, nil
}

func parseNetworkConfiguration(networks map[string]string) ([]proxmoxv1alpha1.VirtualMachineNetwork, error) {
	networkConfiguration := []proxmoxv1alpha1.VirtualMachineNetwork{}

	// Parse networks to use as VirtualMachineSpecTemplateNetwork
	for _, network := range networks {
		networkSplit := strings.Split(network, ",")
		if len(networkSplit) < 2 {
			return nil, fmt.Errorf("invalid format for network configuration: %s", network)
		}
		// Get the network model name
		networkModel := strings.Split(networkSplit[0], "=")[0] // The key of first value
		// Get the network bridge name
		networkBridge := strings.Split(networkSplit[1], "=")[1] // The value of second value
		networkConfiguration = append(networkConfiguration, proxmoxv1alpha1.VirtualMachineNetwork{
			Model:  networkModel,
			Bridge: networkBridge,
		})
	}
	return networkConfiguration, nil
}

// ConfigureVirtualMachine brings disks, networks and PCI devices in line with
// the spec. reservedDevices are drive slots the own-disk code must leave
// alone: the slots of VirtualMachineVolumes attached to this VM, which the
// VirtualMachine controller moves on and off itself.
func (pc *ProxmoxClient) ConfigureVirtualMachine(vm *proxmoxv1alpha1.VirtualMachine, reservedDevices ...string) error {
	err := pc.configureVirtualMachineNetwork(vm)
	if err != nil {
		return err
	}
	err = pc.configureVirtualMachineDisk(vm, reservedDevices)
	if err != nil {
		return err
	}

	err = pc.configureVirtualMachinePCI(vm)
	if err != nil {
		return err
	}
	return nil
}

func (pc *ProxmoxClient) deleteVirtualMachineOption(vm *proxmoxv1alpha1.VirtualMachine,
	option string) (proxmox.Task, error) {
	nodeName := vm.Spec.NodeName
	virtualMachine, err := pc.getVirtualMachine(vm.Name, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for deleting option")
	}
	// Delete option
	taskID, err := virtualMachine.Config(ctx, proxmox.VirtualMachineOption{
		Name:  "delete",
		Value: option,
	})
	return *taskID, err
}

func (pc *ProxmoxClient) updateNetworkConfig(ctx context.Context,
	vm *proxmoxv1alpha1.VirtualMachine, i int, networks []proxmoxv1alpha1.VirtualMachineNetwork) error {
	// Get the network model&bridge name
	networkModel := networks[i].Model
	networkBridge := networks[i].Bridge
	// Update the network configuration
	virtualMachine, err := pc.getVirtualMachine(vm.Name, vm.Spec.NodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for updating network configuration")
	}
	task, err := virtualMachine.Config(ctx, proxmox.VirtualMachineOption{
		Name:  netStr + strconv.Itoa(i),
		Value: networkModel + "," + "bridge=" + networkBridge,
	})
	if err != nil {
		return err
	}
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx, 5, 3)
	if !taskStatus {
		// Return the task.ExitStatus as error
		return &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Error updating network configuration")
		return taskErr
	}
	return nil
}

// func configureVirtualMachineNetwork(vm *proxmoxv1alpha1.VirtualMachine) error {
// // Get desired network configuration
// networks := vm.Spec.Template.Network
// // Get actual network configuration
// virtualMachineNetworks, err := GetNetworkConfiguration(vm)
// if err != nil {
// return err
// }
// log.Log.Info(fmt.Sprintf("Actual network configuration before parser: %v", virtualMachineNetworks))

// // Parse actual network configuration
// virtualMachineNetworksParsed, err := parseNetworkConfiguration(virtualMachineNetworks)
// if err != nil {
// return err
// }
// // DEBUG
// log.Log.Info(fmt.Sprintf("Configuring network for VirtualMachine %s", vm.Name))

// log.Log.Info(fmt.Sprintf("Desired network configuration: %v", *networks))

// log.Log.Info(fmt.Sprintf("Actual network configuration: %v", virtualMachineNetworksParsed))

// // Classify network configurations
// networksToAdd, networksToUpdate, networksToDelete := classifyNetworks(*networks, virtualMachineNetworksParsed)

// // DEBUG
// log.Log.Info(fmt.Sprintf("Networks to add: %v", networksToAdd))
// log.Log.Info(fmt.Sprintf("Networks to update: %v", networksToUpdate))
// log.Log.Info(fmt.Sprintf("Networks to delete: %v", networksToDelete))

// // Apply network changes
// if err := applyNetworkChanges(ctx, vm, networksToAdd, networksToUpdate, networksToDelete); err != nil {
// return err
// }
// return nil
// }

// func classifyNetworks(desiredNetworks, actualNetworks []proxmoxv1alpha1.VirtualMachineSpecTemplateNetwork) (
// networksToAdd, networksToUpdate, networksToDelete []proxmoxv1alpha1.VirtualMachineSpecTemplateNetwork) {
// getKey := func(network proxmoxv1alpha1.VirtualMachineSpecTemplateNetwork) string {
// return "net" + getNetworkIndex(desiredNetworks, &network)
// }
// return classifyItems(desiredNetworks, actualNetworks, getKey)
// }

// func applyNetworkChanges(ctx context.Context, vm *proxmoxv1alpha1.VirtualMachine,
// networksToAdd, networksToUpdate, networksToDelete []proxmoxv1alpha1.VirtualMachineSpecTemplateNetwork) error {
// getModel := func(network proxmoxv1alpha1.VirtualMachineSpecTemplateNetwork) string {
// return "net" + getNetworkIndex(*vm.Spec.Template.Network, &network)
// }
// return applyChanges(ctx, vm, networksToAdd, networksToUpdate,
// networksToDelete, getModel, addNetworkConfig, updateNetworkConfig, "Network")
// }

// func addNetworkConfig(ctx context.Context, vm *proxmoxv1alpha1.VirtualMachine,
// network proxmoxv1alpha1.VirtualMachineSpecTemplateNetwork) error {
// // Add the network configuration
// virtualMachine, err := pc.getVirtualMachine(vm.Name, vm.Spec.NodeName)
// if err != nil {
// log.Log.Error(err, "Error getting VM for adding network configuration")
// }
// _, err = virtualMachine.Config(ctx, proxmox.VirtualMachineOption{
// Name:  "net" + getNetworkIndex(*vm.Spec.Template.Network, &network),
// Value: network.Model + "," + "bridge=" + network.Bridge,
// })
// return err
// }

func (pc *ProxmoxClient) configureVirtualMachineNetwork(vm *proxmoxv1alpha1.VirtualMachine) error {
	// Get desired network configuration
	networks := getNetworks(vm)
	// Get actual network configuration
	virtualMachineNetworks, err := pc.GetNetworkConfiguration(vm)
	if err != nil {
		return err
	}
	virtualMachineNetworksParsed, err := parseNetworkConfiguration(virtualMachineNetworks)
	if err != nil {
		return err
	}
	// Check if network configuration is different
	if !cmp.Equal(networks, virtualMachineNetworksParsed) {
		// The desired network configuration is different than the actual one
		log.Log.Info(fmt.Sprintf("Updating network configuration for VirtualMachine %s", vm.Name))
		// Update the network configuration
		for i := len(networks); i < len(virtualMachineNetworksParsed); i++ {
			// Remove the network configuration
			log.Log.Info(fmt.Sprintf("Removing the network configuration for net%d of VM %s", i, vm.Spec.Name))
			var taskID proxmox.Task
			taskID, err = pc.deleteVirtualMachineOption(vm, "net"+strconv.Itoa(i))
			if err != nil {
				return err
			}
			taskStatus, taskCompleted, taskErr := taskID.WaitForCompleteStatus(ctx, 5, 3)
			if !taskStatus {
				// Return the task.ExitStatus as error
				return &TaskError{ExitStatus: taskID.ExitStatus}
			}
			if !taskCompleted {
				log.Log.Error(taskErr, "Error removing network configuration from VirtualMachine")
			}
		}
		for i := len(virtualMachineNetworksParsed); i < len(networks); i++ {
			// Add the network configuration
			log.Log.Info(fmt.Sprintf("Adding the network configuration for net%d of VM %s", i, vm.Spec.Name))
			err = pc.updateNetworkConfig(ctx, vm, i, networks)
			if err != nil {
				return err
			}
		}
		for i := 0; i < len(virtualMachineNetworksParsed); i++ {
			// Check if the network configuration is different
			if len(networks) != 0 && !cmp.Equal(networks[i], virtualMachineNetworksParsed[i]) {
				// Update the network configuration
				log.Log.Info(fmt.Sprintf("Updating the network configuration for net%d of VM %s", i, vm.Spec.Name))
				// Get the network model&bridge name
				err = pc.updateNetworkConfig(ctx, vm, i, networks)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (pc *ProxmoxClient) GetDiskConfiguration(vm *proxmoxv1alpha1.VirtualMachine) (map[string]string, error) {
	nodeName := vm.Spec.NodeName
	VirtualMachine, err := pc.getVirtualMachine(vm.Name, nodeName)
	if err != nil {
		return make(map[string]string), err
	}
	disks := VirtualMachine.VirtualMachineConfig.MergeDisks()
	// Remove entries with media=cdrom
	for key, value := range disks {
		if strings.Contains(value, "media=cdrom") {
			delete(disks, key)
		}
	}
	return disks, nil
}

func (pc *ProxmoxClient) configureVirtualMachineDisk(vm *proxmoxv1alpha1.VirtualMachine,
	reservedDevices []string) error {
	// Get VM disk spec and actual disk configuration
	disks := getDisks(vm)
	virtualMachineDisks, err := pc.GetDiskConfiguration(vm)
	if err != nil {
		return err
	}
	virtualMachineDisksParsed, err := parseDiskConfiguration(virtualMachineDisks)
	if err != nil {
		return err
	}
	virtualMachineDisksParsed = withoutVolumeDevices(virtualMachineDisksParsed, allDisks(vm), reservedDevices...)

	// Classify disk configurations
	disksToAdd, disksToUpdate, disksToDelete := classifyDisks(disks, virtualMachineDisksParsed)

	// Apply disk changes
	if err := pc.applyDiskChanges(ctx, vm, disksToAdd, disksToUpdate, disksToDelete); err != nil {
		return err
	}
	return nil
}

func classifyDisks(desiredDisks, actualDisks []proxmoxv1alpha1.VirtualMachineDisk) (
	disksToAdd, disksToUpdate, disksToDelete []proxmoxv1alpha1.VirtualMachineDisk) {
	getKey := func(disk proxmoxv1alpha1.VirtualMachineDisk) string {
		return disk.Device
	}
	return classifyItems(desiredDisks, actualDisks, getKey)
}

func (pc *ProxmoxClient) applyDiskChanges(
	ctx context.Context,
	vm *proxmoxv1alpha1.VirtualMachine,
	disksToAdd, disksToUpdate, disksToDelete []proxmoxv1alpha1.VirtualMachineDisk) error {
	getDeviceID := func(disk proxmoxv1alpha1.VirtualMachineDisk) string {
		return disk.Device
	}

	return applyChanges(
		pc,
		ctx,
		vm,
		disksToAdd,
		disksToUpdate,
		disksToDelete,
		getDeviceID,
		pc.addDiskConfig,
		pc.updateDiskConfig,
		"Disk",
	)
}

func parseDiskConfiguration(disks map[string]string) ([]proxmoxv1alpha1.VirtualMachineDisk, error) {
	diskConfiguration := []proxmoxv1alpha1.VirtualMachineDisk{}

	// Parse disks to use as VirtualMachineDisk
	for device, disk := range disks {
		diskSplit := strings.Split(disk, ",")
		if len(diskSplit) < 2 {
			return nil, fmt.Errorf("invalid format for disk configuration: %s", disk)
		}
		// Get the disk storage name
		diskStorage := strings.Split(diskSplit[0], ":")[0] // The key of first value
		// Get the disk size from the key = size
		var diskSize int
		for _, part := range diskSplit {
			if strings.Contains(part, "size") {
				sizeStr := strings.Split(part, "=")[1]
				var err error
				diskSize, err = parseDiskSizeGB(sizeStr)
				if err != nil {
					return nil, err
				}
				break
			}
		}
		diskConfiguration = append(diskConfiguration, proxmoxv1alpha1.VirtualMachineDisk{
			Storage: diskStorage,
			Size:    diskSize,
			Device:  device,
		})
	}
	return diskConfiguration, nil
}

// parseDiskSizeGB converts a Proxmox disk size such as "32G" to whole GB, rounding down.
func parseDiskSizeGB(size string) (int, error) {
	// A size without a unit is a number of bytes.
	number, unit := size, byte(0)
	if size != "" && (size[len(size)-1] < '0' || size[len(size)-1] > '9') {
		number, unit = size[:len(size)-1], size[len(size)-1]
	}
	value, err := strconv.Atoi(number)
	if err != nil {
		return 0, fmt.Errorf("invalid disk size %q: %w", size, err)
	}
	switch unit {
	case 0: // bytes
		return value / (1024 * 1024 * 1024), nil
	case 'K':
		return value / (1024 * 1024), nil
	case 'M':
		return value / 1024, nil
	case 'G':
		return value, nil
	case 'T':
		return value * 1024, nil
	default:
		return 0, fmt.Errorf("unknown unit in disk size %q", size)
	}
}

func (pc *ProxmoxClient) updateDiskConfig(ctx context.Context, vm *proxmoxv1alpha1.VirtualMachine,
	disk proxmoxv1alpha1.VirtualMachineDisk) error {
	logger := log.FromContext(ctx)
	// Get actual disk config to compare storage
	actualDisksMap, err := pc.GetDiskConfiguration(vm)
	if err != nil {
		logger.Error(err, "Error getting actual disk configuration")
		return err
	}
	actualDisks, err := parseDiskConfiguration(actualDisksMap)
	if err != nil {
		logger.Error(err, "Error parsing actual disk configuration")
		return err
	}

	var actualDiskStorage string
	for _, actualDisk := range actualDisks {
		if actualDisk.Device == disk.Device {
			actualDiskStorage = actualDisk.Storage
			break
		}
	}

	// If storage is different, log it and do not update the disk
	if actualDiskStorage != "" && actualDiskStorage != disk.Storage {
		logger.Info(fmt.Sprintf("Storage for disk %s cannot be changed from %s to %s, skipping update for this disk",
			disk.Device, actualDiskStorage, disk.Storage))
		return nil
	}

	virtualMachine, err := pc.getVirtualMachine(vm.Name, vm.Spec.NodeName)
	if err != nil {
		logger.Error(err, "Error getting VM for updating disk configuration")
		return err
	}
	// TODO: Review if I need to track the disk resize task
	_, err = virtualMachine.ResizeDisk(ctx, disk.Device, strconv.Itoa(disk.Size)+"G")
	if err != nil {
		log.Log.Error(err, "Error updating disk configuration for VirtualMachine")
		return err
	}
	logger.Info(fmt.Sprintf("Disk %s updated to size %dG on storage %s", disk.Device, disk.Size, disk.Storage))
	return nil
}

func (pc *ProxmoxClient) addDiskConfig(ctx context.Context, vm *proxmoxv1alpha1.VirtualMachine,
	disk proxmoxv1alpha1.VirtualMachineDisk) error {
	virtualMachine, err := pc.getVirtualMachine(vm.Name, vm.Spec.NodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for updating disk configuration")
		return err
	}
	taskID, err := virtualMachine.Config(ctx, proxmox.VirtualMachineOption{
		Name:  disk.Device,
		Value: disk.Storage + ":" + strconv.Itoa(disk.Size),
	})
	if err != nil {
		log.Log.Error(err, "Error adding disk configuration for VirtualMachine")
		return err
	}
	taskStatus, taskCompleted, taskErr := taskID.WaitForCompleteStatus(ctx, 5, 3)
	if !taskStatus {
		// Return the task.ExitStatus as error
		return &TaskError{ExitStatus: taskID.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Error updating disk configuration for VirtualMachine")
		return nil
	}
	return nil
}

func (pc *ProxmoxClient) CheckVirtualMachineDelta(vm *proxmoxv1alpha1.VirtualMachine) (bool, error) {
	// Compare the actual state of the VM with the desired state
	// If there is a difference, return true
	// I have to call the API here to avoid using cached VM data and then update the cache
	node, err := pc.getNode(ctx, vm.Spec.NodeName)
	if err != nil {
		return false, err
	}
	vmID, err := pc.getVMID(vm.Spec.Name, vm.Spec.NodeName)
	if err != nil {
		return false, err
	}
	VirtualMachine, err := node.VirtualMachine(ctx, vmID)
	if err != nil {
		log.Log.Error(err, "Error getting VM for watching")
		return false, err
	}
	// Update the cache
	pc.setCachedVM(vm.Spec.NodeName, vmID, VirtualMachine)
	// Get actual VM's network configuration
	virtualMachineNetworks, err := pc.GetNetworkConfiguration(vm)
	if err != nil {
		return false, err
	}
	VirtualMachineNetworksParsed, err := parseNetworkConfiguration(virtualMachineNetworks)
	if err != nil {
		return false, err
	}
	virtualMachineDisks, err := pc.GetDiskConfiguration(vm)
	if err != nil {
		return false, err
	}
	VirtualMachineDisksParsed, err := parseDiskConfiguration(virtualMachineDisks)
	if err != nil {
		return false, err
	}
	VirtualMachineDisksParsed = withoutVolumeDevices(VirtualMachineDisksParsed, allDisks(vm))

	VirtualMachineConfig := VirtualMachine.VirtualMachineConfig
	actualVM := VirtualMachineComparison{
		Cores:    derefInt(VirtualMachineConfig.Cores),
		Sockets:  derefInt(VirtualMachineConfig.Sockets),
		Memory:   int(VirtualMachineConfig.Memory),
		Networks: VirtualMachineNetworksParsed,
		Disks:    sortDisks(VirtualMachineDisksParsed),
	}
	// Desired VM
	desiredVM := VirtualMachineComparison{
		Cores:    GetCores(vm),
		Sockets:  getSockets(vm),
		Memory:   GetMemory(vm),
		Networks: getNetworks(vm),
		Disks:    sortDisks(getDisks(vm)),
	}
	// Compare the actual VM with the desired VM
	if !cmp.Equal(actualVM, desiredVM) {
		return true, nil
	}
	return false, nil
}

func sortDisks(disks []proxmoxv1alpha1.VirtualMachineDisk) []proxmoxv1alpha1.VirtualMachineDisk {
	sort.Slice(disks, func(i, j int) bool {
		if disks[i].Storage == disks[j].Storage {
			return disks[i].Device < disks[j].Device
		}
		return disks[i].Storage < disks[j].Storage
	})
	return disks
}

func getNextVMID(client *proxmox.Client) (int, error) {
	cluster, err := client.Cluster(ctx)
	if err != nil {
		return 0, err
	}
	vmID, err := cluster.NextID(ctx)
	if err != nil {
		return 0, err
	}
	return vmID, nil
}

func (pc *ProxmoxClient) getVirtualMachine(vmName, nodeName string) (*proxmox.VirtualMachine, error) {
	node, err := pc.getNode(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	vmID, err := pc.getVMID(vmName, nodeName)
	if err != nil {
		return nil, err
	}
	// Check cache
	if vm := pc.getCachedVM(nodeName, vmID); vm != nil {
		return vm, nil
	}
	VirtualMachine, err := node.VirtualMachine(ctx, vmID)
	if err != nil {
		return nil, err
	}
	// Cache it
	pc.setCachedVM(nodeName, vmID, VirtualMachine)
	return VirtualMachine, nil
}

func (pc *ProxmoxClient) configureVirtualMachinePCI(vm *proxmoxv1alpha1.VirtualMachine) error {
	desiredPCIs := getPciDevices(vm)
	actualPCIsMap, err := pc.GetPCIConfiguration(vm.Name, vm.Spec.NodeName)
	if err != nil {
		return err
	}
	actualPCIs := make(map[string]proxmoxv1alpha1.PciDevice)
	for key, pciString := range actualPCIsMap {
		pci, err := parseSinglePCIConfiguration(pciString)
		if err != nil {
			log.Log.Error(err, "error parsing PCI configuration, skipping", "pciString", pciString)
			continue
		}
		actualPCIs[key] = pci
	}
	// Apply PCI changes
	if len(desiredPCIs) > 0 {
		reboot, err := pc.ApplyPCIChanges(vm, desiredPCIs, actualPCIs)
		if err != nil {
			return err
		}
		if reboot {
			// Rebooting VM spawns two different tasks, one for stopping and one for starting
			// and unfortunately you can't track the start so
			// here we should do stop and start separately
			// Stop VM
			err = pc.StopVM(vm.Name, vm.Spec.NodeName)
			if err != nil {
				log.Log.Error(err, "Error stopping VirtualMachine")
				return err
			}
			// TODO: Implement something more logical
			// Start VM
			VirtualMachine, err := pc.getVirtualMachine(vm.Name, vm.Spec.NodeName)
			if err != nil {
				log.Log.Error(err, "Error getting VM")
				return err
			}
			task, err := VirtualMachine.Start(ctx)
			if err != nil {
				log.Log.Error(err, "Error starting VirtualMachine")
				return err
			}
			taskStatus, taskCompleted, err := task.WaitForCompleteStatus(ctx, 5, 3)
			// A failed task also sets err, that one is returned as a TaskError below
			if err != nil && !taskCompleted {
				log.Log.Error(err, "Error starting VirtualMachine")
				return err
			}
			if !taskStatus {
				return &TaskError{ExitStatus: task.ExitStatus}
			}
			if !taskCompleted {
				return err
			}
		}
	}

	return nil
}

func (pc *ProxmoxClient) GetPCIConfiguration(vmName, nodeName string) (map[string]string, error) {
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		return make(map[string]string), err
	}
	PCIs := VirtualMachine.VirtualMachineConfig.HostPCIs
	return PCIs, nil
}

func (pc *ProxmoxClient) ApplyPCIChanges(vm *proxmoxv1alpha1.VirtualMachine, desiredPCIs []proxmoxv1alpha1.PciDevice,
	actualPCIs map[string]proxmoxv1alpha1.PciDevice) (bool, error) {
	reboot := false
	for i, desiredPCI := range desiredPCIs {
		indexStr := fmt.Sprintf("hostpci%d", i)
		if actualPCI, ok := actualPCIs[indexStr]; ok {
			// Device exists, check if it needs update
			if !reflect.DeepEqual(actualPCI, desiredPCI) {
				log.Log.Info(fmt.Sprintf("Updating PCI device %s for VirtualMachine %s", indexStr, vm.Name))
				if err := pc.updatePCIConfig(vm, indexStr, desiredPCI); err != nil {
					return false, err
				}
				reboot = true
			}
			delete(actualPCIs, indexStr)
		} else {
			// Device does not exist, add it
			log.Log.Info(fmt.Sprintf("Adding PCI device %s to VirtualMachine %s", desiredPCI.DeviceID, vm.Name))
			if err := pc.updatePCIConfig(vm, indexStr, desiredPCI); err != nil {
				return false, err
			}
			reboot = true
		}
	}

	// Delete any remaining actual PCI devices that are not in the desired spec
	for indexStr := range actualPCIs {
		log.Log.Info(fmt.Sprintf("Deleting PCI device %s of VirtualMachine %s", indexStr, vm.Name))
		task, err := pc.deleteVirtualMachineOption(vm, indexStr)
		if err != nil {
			return false, err
		}
		taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx, 5, 3)
		if !taskStatus {
			return false, &TaskError{ExitStatus: task.ExitStatus}
		}
		if !taskCompleted {
			return false, taskErr
		}
		reboot = true
	}
	return reboot, nil
}

func (pc *ProxmoxClient) updatePCIConfig(vm *proxmoxv1alpha1.VirtualMachine, index string,
	pci proxmoxv1alpha1.PciDevice) error {
	vmName, nodeName := vm.Name, vm.Spec.NodeName
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM")
		return err
	}

	task, err := VirtualMachine.Config(ctx, proxmox.VirtualMachineOption{
		Name:  index,
		Value: buildPCIOptions(pci),
	})
	if err != nil {
		log.Log.Error(err, "Error updating PCI configuration for VirtualMachine")
		return err
	}
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx, 5, 3)
	if !taskStatus {
		return &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		return taskErr
	}
	return nil
}

func parseSinglePCIConfiguration(pci string) (proxmoxv1alpha1.PciDevice, error) {
	var pciConfig proxmoxv1alpha1.PciDevice
	pciSplit := strings.Split(pci, ",")

	// Check for mapped device
	if strings.HasPrefix(pciSplit[0], "mapping=") {
		pciConfig.Type = "mapped"
		pciConfig.DeviceID = strings.TrimPrefix(pciSplit[0], "mapping=")
	} else {
		pciConfig.Type = "raw"
		pciConfig.DeviceID = pciSplit[0]
	}

	for _, pciSplit := range pciSplit[1:] {
		kv := strings.SplitN(pciSplit, "=", 2)
		if len(kv) != 2 {
			return proxmoxv1alpha1.PciDevice{}, fmt.Errorf("invalid format for PCI configuration: %s", pciSplit)
		}
		key := kv[0]

		// Check for the PCIE and x-vga keys
		switch key {
		case "pcie":
			pciConfig.PCIE = true
		case "x-vga":
			pciConfig.PrimaryGPU = true
		}
	}
	return pciConfig, nil
}

func buildPCIOptions(pci proxmoxv1alpha1.PciDevice) string {
	var pciOptions []string
	if pci.Type == "mapped" {
		pciOptions = append(pciOptions, "mapping="+pci.DeviceID)
	} else {
		pciOptions = append(pciOptions, pci.DeviceID)
	}
	if pci.PCIE {
		pciOptions = append(pciOptions, "pcie=1")
	}
	if pci.PrimaryGPU {
		pciOptions = append(pciOptions, "x-vga=1")
	}
	// Join only if there are extra pciOptions beyond the device ID or mapping
	return strings.Join(pciOptions, ",")
}

// func revertVirtualMachineOption(vmName, nodeName, value string) error {
// 	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
// 	if err != nil {
// 		log.Log.Error(err, "Error getting VM for reverting")
// 	}
// 	revertTask, err := VirtualMachine.Config(ctx, proxmox.VirtualMachineOption{
// 		Name:  "revert",
// 		Value: value,
// 	})
// 	if err != nil {
// 		log.Log.Error(err, "Error reverting VirtualMachine")
// 	}
// 	taskStatus, taskCompleted, taskErr := revertTask.WaitForCompleteStatus(ctx, 5, 3)
// 	if !taskStatus {
// 		// Return the task.ExitStatus as error
// 		return &TaskError{ExitStatus: revertTask.ExitStatus}
// 	}
// 	if !taskCompleted {
// 		log.Log.Error(taskErr, "Error occurred while reverting VirtualMachine")
// 		return taskErr
// 	}
// 	return nil
// }

func (pc *ProxmoxClient) RebootVM(vmName, nodeName string) error {
	virtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for rebooting")
	}
	// Reboot VM
	task, err := virtualMachine.Reboot(ctx)
	if err != nil {
		log.Log.Error(err, "Error rebooting VirtualMachine %s", vmName)
	}
	taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx, 5, 3)
	if !taskStatus {
		// Return the task.ExitStatus as error
		return &TaskError{ExitStatus: task.ExitStatus}
	}
	if !taskCompleted {
		log.Log.Error(taskErr, "Error rebooting VirtualMachine")
		return taskErr
	}
	return nil
}

func (pc *ProxmoxClient) ApplyAdditionalConfiguration(vm Resource) error {
	var vmName, nodeName string
	var additionalConfig map[string]string
	// vm could be either VirtualMachine or VirtualMachineTemplate
	if vm.GetObjectKind().GroupVersionKind().Kind == "VirtualMachine" {
		vmName = vm.(*proxmoxv1alpha1.VirtualMachine).Spec.Name
		nodeName = vm.(*proxmoxv1alpha1.VirtualMachine).Spec.NodeName
		additionalConfig = vm.(*proxmoxv1alpha1.VirtualMachine).Spec.AdditionalConfig
	} else if vm.GetObjectKind().GroupVersionKind().Kind == "VirtualMachineTemplate" {
		vmName = vm.(*proxmoxv1alpha1.VirtualMachineTemplate).Spec.Name
		nodeName = vm.(*proxmoxv1alpha1.VirtualMachineTemplate).Spec.NodeName
		additionalConfig = vm.(*proxmoxv1alpha1.VirtualMachineTemplate).Spec.AdditionalConfig
	}

	// Get VirtualMachine
	VirtualMachine, err := pc.getVirtualMachine(vmName, nodeName)
	if err != nil {
		log.Log.Error(err, "Error getting VM for applying additional configuration")
		return err
	}
	// Apply additional configuration
	for key, value := range additionalConfig {
		var task *proxmox.Task
		task, err = VirtualMachine.Config(ctx, proxmox.VirtualMachineOption{
			Name:  key,
			Value: value,
		})
		if err != nil {
			log.Log.Error(err, "Error applying additional configuration")
		}
		taskStatus, taskCompleted, taskErr := task.WaitForCompleteStatus(ctx, 5, 3)
		if !taskStatus {
			// Return the task.ExitStatus as error
			return &TaskError{ExitStatus: task.ExitStatus}
		}
		if !taskCompleted {
			log.Log.Error(taskErr, "Error applying additional configuration")
			return taskErr
		}
	}
	// Check if there is a need to reboot the VM
	pendingConfig, err := VirtualMachine.Pending(ctx)
	if err != nil {
		log.Log.Error(err, "Error getting pending configuration")
		return err
	}
	var reboot bool
	// TODO: Re-think about the watching pendingConfig
	for _, config := range *pendingConfig {
		if config.Pending != nil {
			reboot = true
			break
		}
	}
	if reboot {
		// Reboot the VM
		err = pc.RebootVM(vmName, nodeName)
		if err != nil {
			log.Log.Error(err, "Error rebooting VirtualMachine")
		}
	}
	return nil
}

func (pc *ProxmoxClient) IsVirtualMachineReady(obj Resource) (bool, error) {
	var vmName, nodeName string
	objectKind := obj.GetObjectKind()
	switch objectKind.GroupVersionKind().Kind {
	case "VirtualMachine":
		vmName = obj.(*proxmoxv1alpha1.VirtualMachine).Spec.Name
		nodeName = obj.(*proxmoxv1alpha1.VirtualMachine).Spec.NodeName
	case "VirtualMachineTemplate":
		vmName = obj.(*proxmoxv1alpha1.VirtualMachineTemplate).Spec.Name
		nodeName = obj.(*proxmoxv1alpha1.VirtualMachineTemplate).Spec.NodeName
	}
	// Get VM ID
	vmID, err := pc.getVMID(vmName, nodeName)
	if err != nil {
		return false, err
	}
	if vmID == 0 {
		return false, nil
	}

	// Fetch fresh VM state from the API instead of using the cache.
	node, err := pc.getNode(ctx, nodeName)
	if err != nil {
		return false, err
	}
	VirtualMachine, err := node.VirtualMachine(ctx, vmID)
	if err != nil {
		log.Log.Error(err, "Error getting VM for checking readiness")
		return false, err
	}

	lock := VirtualMachine.Lock
	if lock != "" {
		return false, nil
	}
	return true, nil
}

// Helper functions

func GetCores(vm *proxmoxv1alpha1.VirtualMachine) int {
	if CheckVMType(vm) == VirtualMachineTemplateType {
		return vm.Spec.Template.Cores
	}
	return vm.Spec.VMSpec.Cores
}

func GetMemory(vm *proxmoxv1alpha1.VirtualMachine) int {
	if CheckVMType(vm) == VirtualMachineTemplateType {
		return vm.Spec.Template.Memory
	}
	return vm.Spec.VMSpec.Memory
}

func getSockets(vm *proxmoxv1alpha1.VirtualMachine) int {
	if CheckVMType(vm) == VirtualMachineTemplateType {
		return vm.Spec.Template.Socket
	}
	return vm.Spec.VMSpec.Socket
}

// allDisks returns every drive in the spec, owned or attached by volumeRef.
func allDisks(vm *proxmoxv1alpha1.VirtualMachine) []proxmoxv1alpha1.VirtualMachineDisk {
	if CheckVMType(vm) == VirtualMachineTemplateType {
		return vm.Spec.Template.Disk
	}
	return vm.Spec.VMSpec.Disk
}

// getDisks returns the drives the VM owns. Volumes attached by volumeRef are
// reconciled separately and must not look like disks to create or resize.
func getDisks(vm *proxmoxv1alpha1.VirtualMachine) []proxmoxv1alpha1.VirtualMachineDisk {
	return OwnDisks(allDisks(vm))
}

// VolumeRefs returns the drives of the spec that attach a VirtualMachineVolume.
func VolumeRefs(vm *proxmoxv1alpha1.VirtualMachine) []proxmoxv1alpha1.VirtualMachineDisk {
	return VolumeDisks(allDisks(vm))
}

func getNetworks(vm *proxmoxv1alpha1.VirtualMachine) []proxmoxv1alpha1.VirtualMachineNetwork {
	var networks *[]proxmoxv1alpha1.VirtualMachineNetwork
	if CheckVMType(vm) == VirtualMachineTemplateType {
		networks = vm.Spec.Template.Network
	} else {
		networks = vm.Spec.VMSpec.Network
	}

	if networks == nil {
		return nil
	}
	return *networks
}

func getPciDevices(vm *proxmoxv1alpha1.VirtualMachine) []proxmoxv1alpha1.PciDevice {
	if CheckVMType(vm) == VirtualMachineTemplateType {
		return vm.Spec.Template.PciDevices
	}
	return vm.Spec.VMSpec.PciDevices
}

// scratchCreateOptions builds the options a VM built from scratch is created
// with: sizing, name, the disks the VM owns and its ports. The install medium
// is optional: a machine that boots from an attached VirtualMachineVolume has
// none, and an option with an empty name is what Proxmox rejects as
// "_root: property is not defined in schema".
func scratchCreateOptions(vm *proxmoxv1alpha1.VirtualMachine) []proxmox.VirtualMachineOption {
	virtualMachineSpec := vm.Spec.VMSpec
	opts := []proxmox.VirtualMachineOption{
		{Name: virtualMachineSocketOption, Value: virtualMachineSpec.Socket},
		{Name: virtualMachineCPUOption, Value: virtualMachineSpec.Cores},
		{Name: virtualMachineMemoryOption, Value: virtualMachineSpec.Memory},
	}
	if osImage := virtualMachineSpec.OSImage; osImage.Name != "" {
		opts = append(opts, proxmox.VirtualMachineOption{Name: osImage.Name, Value: osImage.Value + ",media=cdrom"})
	}
	opts = append(opts, proxmox.VirtualMachineOption{Name: "name", Value: vm.Spec.Name})
	// Drives that attach a VirtualMachineVolume are reassigned onto the VM
	// after it exists; only the disks the VM owns are created with it.
	for _, disk := range OwnDisks(virtualMachineSpec.Disk) {
		opts = append(opts, proxmox.VirtualMachineOption{
			Name:  disk.Device,
			Value: disk.Storage + ":" + strconv.Itoa(disk.Size),
		})
	}
	if virtualMachineSpec.Network != nil {
		for i, network := range *virtualMachineSpec.Network {
			opts = append(opts, proxmox.VirtualMachineOption{
				Name:  "net" + strconv.Itoa(i),
				Value: network.Model + ",bridge=" + network.Bridge,
			})
		}
	}
	return opts
}
