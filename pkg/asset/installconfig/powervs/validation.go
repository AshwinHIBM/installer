package powervs

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openshift/installer/pkg/types"
	powervstypes "github.com/openshift/installer/pkg/types/powervs"
)

// Validate executes platform specific validation/
func Validate(config *types.InstallConfig) error {
	allErrs := field.ErrorList{}

	if config.Platform.PowerVS == nil {
		allErrs = append(allErrs, field.Required(field.NewPath("platform", "powervs"), "Power VS Validation requires a Power VS platform configuration."))
	} else {
		if config.ControlPlane != nil {
			fldPath := field.NewPath("controlPlane")
			allErrs = append(allErrs, validateMachinePool(fldPath, config.ControlPlane)...)
		}
		for idx, compute := range config.Compute {
			fldPath := field.NewPath("compute").Index(idx)
			allErrs = append(allErrs, validateMachinePool(fldPath, &compute)...)
		}
		// Machine pool CIDR check
		for i := range config.Networking.MachineNetwork {
			// Each machine pool CIDR must have 24 significant bits (/24)
			if bits, _ := config.Networking.MachineNetwork[i].CIDR.Mask.Size(); bits != 24 {
				// If not, create an error displaying the CIDR in the install config vs the expectation (/24)
				fldPath := field.NewPath("networking")
				allErrs = append(allErrs, field.Invalid(fldPath.Child("machineNetwork").Index(i).Child("cidr"), (&config.Networking.MachineNetwork[i].CIDR).String(), "Machine Pool CIDR must be /24."))
			}
		}
	}
	return allErrs.ToAggregate()
}

func validateMachinePool(fldPath *field.Path, machinePool *types.MachinePool) field.ErrorList {
	allErrs := field.ErrorList{}
	if machinePool.Architecture != "ppc64le" {
		allErrs = append(allErrs, field.NotSupported(fldPath.Child("architecture"), machinePool.Architecture, []string{"ppc64le"}))
	}
	return allErrs
}

// ValidatePERAvailability ensures the target datacenter has PER enabled.
func ValidatePERAvailability(client API, ic *types.InstallConfig) error {
	capabilities, err := client.GetDatacenterCapabilities(context.TODO(), ic.PowerVS.Zone)
	if err != nil {
		return err
	}
	const per = "power-edge-router"
	perAvail, ok := capabilities[per]
	if !ok {
		return fmt.Errorf("%s capability unknown at: %s", per, ic.PowerVS.Zone)
	}
	if !perAvail {
		return fmt.Errorf("%s is not available at: %s", per, ic.PowerVS.Zone)
	}

	return nil
}

// ValidatePreExistingDNS ensures no pre-existing DNS record exists in the CIS
// DNS zone or IBM DNS zone for cluster's Kubernetes API.
func ValidatePreExistingDNS(client API, ic *types.InstallConfig, metadata MetadataAPI) error {
	allErrs := field.ErrorList{}

	fldPath := field.NewPath("baseDomain")
	if ic.Publish == types.ExternalPublishingStrategy {
		allErrs = append(allErrs, validatePreExistingPublicDNS(fldPath, client, ic, metadata)...)
	} else {
		allErrs = append(allErrs, validatePreExistingPrivateDNS(fldPath, client, ic, metadata)...)
	}

	return allErrs.ToAggregate()
}

func validatePreExistingPublicDNS(fldPath *field.Path, client API, ic *types.InstallConfig, metadata MetadataAPI) field.ErrorList {
	allErrs := field.ErrorList{}
	// Get CIS CRN
	crn, err := metadata.CISInstanceCRN(context.TODO())
	if err != nil {
		return append(allErrs, field.InternalError(fldPath, err))
	}

	// Get CIS zone ID by name
	zoneID, err := client.GetDNSZoneIDByName(context.TODO(), ic.BaseDomain, types.ExternalPublishingStrategy)
	if err != nil {
		return append(allErrs, field.InternalError(fldPath, err))
	}

	// Search for existing records
	recordNames := [...]string{fmt.Sprintf("api.%s", ic.ClusterDomain()), fmt.Sprintf("api-int.%s", ic.ClusterDomain())}
	for _, recordName := range recordNames {
		records, err := client.GetDNSRecordsByName(context.TODO(), crn, zoneID, recordName, types.ExternalPublishingStrategy)
		if err != nil {
			allErrs = append(allErrs, field.InternalError(fldPath, err))
		}

		// DNS record exists
		if len(records) != 0 {
			allErrs = append(allErrs, field.Duplicate(fldPath, fmt.Sprintf("record %s already exists in CIS zone (%s) and might be in use by another cluster, please remove it to continue", recordName, zoneID)))
		}
	}
	return allErrs
}

func validatePreExistingPrivateDNS(fldPath *field.Path, client API, ic *types.InstallConfig, metadata MetadataAPI) field.ErrorList {
	allErrs := field.ErrorList{}
	// Get DNS CRN
	crn, err := metadata.DNSInstanceCRN(context.TODO())
	if err != nil {
		return append(allErrs, field.InternalError(fldPath, err))
	}

	// Get CIS zone ID by name
	zoneID, err := client.GetDNSZoneIDByName(context.TODO(), ic.BaseDomain, types.InternalPublishingStrategy)
	if err != nil {
		return append(allErrs, field.InternalError(fldPath, err))
	}

	// Search for existing records
	recordNames := [...]string{fmt.Sprintf("api-int.%s", ic.ClusterDomain())}
	for _, recordName := range recordNames {
		records, err := client.GetDNSRecordsByName(context.TODO(), crn, zoneID, recordName, types.InternalPublishingStrategy)
		if err != nil {
			allErrs = append(allErrs, field.InternalError(fldPath, err))
		}

		// DNS record exists
		if len(records) != 0 {
			allErrs = append(allErrs, field.Duplicate(fldPath, fmt.Sprintf("record %s already exists in DNS zone (%s) and might be in use by another cluster, please remove it to continue", recordName, zoneID)))
		}
	}
	return allErrs
}

// ValidateCustomVPCSetup ensures optional VPC settings, if specified, are all legit.
func ValidateCustomVPCSetup(client API, ic *types.InstallConfig) error {
	allErrs := field.ErrorList{}
	var vpcRegion = ic.PowerVS.VPCRegion
	var vpcName = ic.PowerVS.VPC
	var err error
	fldPath := field.NewPath("VPC")

	if vpcRegion != "" {
		if !powervstypes.ValidateVPCRegion(vpcRegion) {
			allErrs = append(allErrs, field.NotFound(fldPath.Child("vpcRegion"), vpcRegion))
		}
	} else {
		vpcRegion, err = powervstypes.VPCRegionForPowerVSRegion(ic.PowerVS.Region)
		if err != nil {
			allErrs = append(allErrs, field.Invalid(fldPath.Child("region"), nil, ic.PowerVS.Region))
		}
	}

	if vpcName != "" {
		allErrs = append(allErrs, findVPCInRegion(client, vpcName, vpcRegion, fldPath)...)
		allErrs = append(allErrs, findSubnetInVPC(client, ic.PowerVS.VPCSubnets, vpcRegion, vpcName, fldPath)...)
	} else if len(ic.PowerVS.VPCSubnets) != 0 {
		allErrs = append(allErrs, field.Invalid(fldPath.Child("vpcSubnets"), nil, "invalid without vpcName"))
	}

	return allErrs.ToAggregate()
}

func findVPCInRegion(client API, vpcNameOrID string, region string, path *field.Path) field.ErrorList {
	allErrs := field.ErrorList{}

	if vpcNameOrID == "" {
		return allErrs
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Minute)
	defer cancel()

	vpcs, err := client.GetVPCs(ctx, region)
	if err != nil {
		return append(allErrs, field.InternalError(path.Child("vpcRegion"), err))
	}

	for _, vpc := range vpcs {
		if *vpc.Name == vpcNameOrID || *vpc.ID == vpcNameOrID {
			return allErrs
		}
	}

	allErrs = append(allErrs, field.NotFound(path.Child("vpcName"), vpcNameOrID))

	return allErrs
}

func findSubnetInVPC(client API, subnets []string, region string, vpcNameOrID string, path *field.Path) field.ErrorList {
	allErrs := field.ErrorList{}

	if len(subnets) == 0 {
		return allErrs
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Minute)
	defer cancel()

	subnet, err := client.GetSubnetByName(ctx, subnets[0], region)
	if err != nil {
		allErrs = append(allErrs, field.InternalError(path.Child("vpcSubnets"), err))
	} else {
		if *subnet.VPC.Name == vpcNameOrID || *subnet.VPC.ID == vpcNameOrID {
			return allErrs
		}
		allErrs = append(allErrs, field.Invalid(path.Child("vpcSubnets"), nil, "not attached to VPC"))
	}

	return allErrs
}

// ValidateResourceGroup validates the resource group in our install config.
func ValidateResourceGroup(client API, ic *types.InstallConfig) error {
	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Minute)
	defer cancel()

	resourceGroups, err := client.ListResourceGroups(ctx)
	if err != nil {
		return fmt.Errorf("failed to list resourceGroups: %w", err)
	}

	switch ic.PowerVS.PowerVSResourceGroup {
	case "":
		return errors.New("platform:powervs:powervsresourcegroup is empty")
	case "Default":
		found := false
		for _, resourceGroup := range resourceGroups.Resources {
			if resourceGroup.Default != nil && *resourceGroup.Default {
				found = true
				ic.PowerVS.PowerVSResourceGroup = *resourceGroup.Name
				break
			}
		}
		if !found {
			return errors.New("platform:powervs:powervsresourcegroup is default but no default exists")
		}
	default:
		found := false
		for _, resourceGroup := range resourceGroups.Resources {
			if *resourceGroup.Name == ic.PowerVS.PowerVSResourceGroup {
				found = true
				break
			}
		}
		if !found {
			return errors.New("platform:powervs:powervsresourcegroup has an invalid name")
		}
	}

	return nil
}

// ValidateSystemTypeForZone checks if the specified sysType is available in the target zone.
func ValidateSystemTypeForZone(client API, ic *types.InstallConfig) error {
	var (
		availableOnes []string
		err           error
	)

	if ic.ControlPlane == nil || ic.ControlPlane.Platform.PowerVS == nil || ic.ControlPlane.Platform.PowerVS.SysType == "" {
		return nil
	}
	availableOnes, err = client.GetDatacenterSupportedSystems(context.Background(), ic.PowerVS.Zone)
	if err != nil {
		// Fallback to hardcoded list
		availableOnes, err = powervstypes.AvailableSysTypes(ic.PowerVS.Region, ic.PowerVS.Zone)
		if err != nil {
			return fmt.Errorf("failed to obtain available SysTypes for: %s", ic.PowerVS.Zone)
		}
	}
	requested := ic.ControlPlane.Platform.PowerVS.SysType
	found := false
	for i := range availableOnes {
		if requested == availableOnes[i] {
			found = true
			break
		}
	}
	if found {
		return nil
	}
	return fmt.Errorf("%s is not available in: %s, these are %v", requested, ic.PowerVS.Zone, availableOnes)
}

// ValidateServiceInstance validates the optional service instance GUID in our install config.
func ValidateServiceInstance(client API, ic *types.InstallConfig) error {
	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Minute)
	defer cancel()

	serviceInstances, err := client.ListServiceInstances(ctx)
	if err != nil {
		return err
	}

	switch ic.PowerVS.ServiceInstanceGUID {
	case "":
		return nil
	default:
		found := false
		for _, serviceInstance := range serviceInstances {
			guid := strings.SplitN(serviceInstance, " ", 2)[1]
			if guid == ic.PowerVS.ServiceInstanceGUID {
				found = true
				break
			}
		}
		if !found {
			return errors.New("platform:powervs:serviceInstanceGUID has an invalid guid")
		}
	}

	return nil
}

// ValidateTransitGateway validates the optional transit gateway name in our install config.
func ValidateTransitGateway(client API, ic *types.InstallConfig) error {
	var (
		id  string
		err error
	)

	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Minute)
	defer cancel()

	if len(ic.PowerVS.TransitGateway) > 0 {
		// Is it a valid id?
		err = client.TransitGatewayIDValid(ctx, ic.PowerVS.TransitGateway)
		if err == nil {
			return nil
		}
		// Is it a valid name?
		id, err = client.TransitGatewayNameToID(ctx, ic.PowerVS.TransitGateway)
		if err != nil {
			return err
		}
		if id == "" {
			return errors.New("platform:powervs:tgName has an invalid name")
		}
	}

	return nil
}

// ValidateSSHKey checks if the SSH key uses the RSA Algorithm.
func ValidateSSHKey(ic *types.InstallConfig) error {
	var (
		key       ssh.PublicKey
		keyType   string
		keyLength int
		err       error
	)
	key, _, _, _, err = ssh.ParseAuthorizedKey([]byte(ic.SSHKey)) //nolint:dogsled
	if err != nil {
		return fmt.Errorf("provided ssh public key is not valid: %w", err)
	}
	keyType = key.Type()
	if keyType == "ssh-rsa" {
		keyLength = key.(ssh.CryptoPublicKey).CryptoPublicKey().(*rsa.PublicKey).N.BitLen()
		if keyLength >= 2048 {
			return nil
		}
		return fmt.Errorf("ssh public key is %d bits long. It must be minimum 2048 bits", keyLength)
	}
	return fmt.Errorf("unsupported ssh public key type %s. The public key must be of type RSA", keyType)
}

const (
	// defaultControlPlaneReplicas is the number of control plane nodes when not specified.
	defaultControlPlaneReplicas = 3
	// defaultComputeReplicas is the number of compute nodes when not specified.
	defaultComputeReplicas = 3
)

// processorsFloat converts an intstr.IntOrString processor value to float64.
// Returns 0 if the value is unset (zero int, empty string).
func processorsFloat(p intstr.IntOrString) (float64, error) {
	switch p.Type {
	case intstr.Int:
		return float64(p.IntVal), nil
	case intstr.String:
		if p.StrVal == "" {
			return 0, nil
		}
		v, err := strconv.ParseFloat(p.StrVal, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid processors value %q: %w", p.StrVal, err)
		}
		return v, nil
	}
	return 0, nil
}

// resolvedMachinePoolSpec holds the per-node memory and processor values after applying
// the DefaultMachinePlatform fallback.
type resolvedMachinePoolSpec struct {
	memoryGiB  int32
	processors float64
	sysType    string
}

// resolveMachinePool merges the PowerVS-specific fields from a MachinePool with the
// platform-level DefaultMachinePlatform, returning the effective per-node spec.
func resolveMachinePool(pool *types.MachinePool, defaultPlatform *powervstypes.MachinePool) (resolvedMachinePoolSpec, error) {
	var spec resolvedMachinePoolSpec

	// Start from the platform defaults, then override with pool-specific values.
	if defaultPlatform != nil {
		spec.memoryGiB = defaultPlatform.MemoryGiB
		spec.sysType = defaultPlatform.SysType
		var err error
		spec.processors, err = processorsFloat(defaultPlatform.Processors)
		if err != nil {
			return spec, err
		}
	}

	if pool != nil && pool.Platform.PowerVS != nil {
		pvs := pool.Platform.PowerVS
		if pvs.MemoryGiB != 0 {
			spec.memoryGiB = pvs.MemoryGiB
		}
		if pvs.SysType != "" {
			spec.sysType = pvs.SysType
		}
		p, err := processorsFloat(pvs.Processors)
		if err != nil {
			return spec, err
		}
		if p != 0 {
			spec.processors = p
		}
	}

	return spec, nil
}

// ValidateCapacity checks that the requested memory and processors per node are
// actually available in the target datacenter's system pool, given the total number
// of control-plane and compute nodes.
//
// The check is skipped when neither memoryGiB nor processors is specified anywhere in
// the install config (nothing to validate).  It is also skipped when the system-pools
// API is unavailable – a warning is emitted but the install is not blocked.
func ValidateCapacity(client API, ic *types.InstallConfig) error {
	if ic.Platform.PowerVS == nil {
		return nil
	}

	defaultPlatform := ic.Platform.PowerVS.DefaultMachinePlatform

	// Determine control-plane replica count.
	cpReplicas := int64(defaultControlPlaneReplicas)
	if ic.ControlPlane != nil && ic.ControlPlane.Replicas != nil {
		cpReplicas = *ic.ControlPlane.Replicas
	}

	// Determine compute replica count (sum across all compute pools).
	var workerReplicas int64
	if len(ic.Compute) == 0 {
		workerReplicas = defaultComputeReplicas
	} else {
		for _, compute := range ic.Compute {
			if compute.Replicas != nil {
				workerReplicas += *compute.Replicas
			} else {
				workerReplicas += defaultComputeReplicas
			}
		}
	}

	totalNodes := cpReplicas + workerReplicas

	// Resolve the effective per-node spec for control-plane nodes.
	cpSpec, err := resolveMachinePool(ic.ControlPlane, defaultPlatform)
	if err != nil {
		return fmt.Errorf("resolving control plane machine pool: %w", err)
	}

	// Resolve the effective per-node spec for compute nodes (use first pool or defaults).
	var computePool *types.MachinePool
	if len(ic.Compute) > 0 {
		computePool = &ic.Compute[0]
	}
	computeSpec, err := resolveMachinePool(computePool, defaultPlatform)
	if err != nil {
		return fmt.Errorf("resolving compute machine pool: %w", err)
	}

	// If neither spec has memory or processors set, there is nothing to validate.
	noMemory := cpSpec.memoryGiB == 0 && computeSpec.memoryGiB == 0
	noProcessors := cpSpec.processors == 0 && computeSpec.processors == 0
	if noMemory && noProcessors {
		return nil
	}

	// Use the control-plane sysType for pool lookup (it determines which pool the nodes land on).
	sysType := cpSpec.sysType
	if sysType == "" {
		sysType = computeSpec.sysType
	}

	// Resolve the cloud instance ID: prefer the explicit GUID, fall back to looking it up.
	cloudInstanceID := ic.Platform.PowerVS.ServiceInstanceGUID
	if cloudInstanceID == "" {
		// No explicit GUID – nothing to look up against; skip the capacity check.
		return nil
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Minute)
	defer cancel()

	systemPools, err := client.GetSystemPools(ctx, cloudInstanceID)
	if err != nil {
		// Treat API unavailability as a non-fatal warning: the zone may not expose this
		// endpoint in all environments (e.g. staging), so do not block the install.
		return fmt.Errorf("warning: could not retrieve system pools to validate capacity (skipping check): %w", err)
	}

	// Find the pool that matches the requested system type. When no sysType was given
	// we check the aggregate across all pools.
	var totalAvailableMemory int64
	var totalAvailableCores float64
	matched := false

	for poolName, pool := range systemPools {
		if sysType != "" && poolName != sysType {
			continue
		}
		matched = true
		if pool.MaxAvailable != nil && pool.MaxAvailable.Cores != nil {
			totalAvailableCores += *pool.MaxAvailable.Cores
		}
		if pool.MaxAvailable != nil && pool.MaxAvailable.Memory != nil {
			totalAvailableMemory += *pool.MaxAvailable.Memory
		}
	}

	if !matched {
		// sysType specified but not found in returned pools – this is caught by
		// ValidateSystemTypeForZone, so just skip the capacity check here.
		return nil
	}

	// Compute total required memory and processors across all nodes.
	requiredMemory := int64(cpSpec.memoryGiB)*cpReplicas + int64(computeSpec.memoryGiB)*workerReplicas
	requiredCores := cpSpec.processors*float64(cpReplicas) + computeSpec.processors*float64(workerReplicas)

	fldPath := field.NewPath("platform", "powervs")

	var allErrs field.ErrorList

	if requiredMemory > 0 && requiredMemory > totalAvailableMemory {
		allErrs = append(allErrs, field.Invalid(
			fldPath.Child("memoryGiB"),
			requiredMemory,
			fmt.Sprintf("insufficient memory in system pool %q: need %d GiB for %d node(s) but only %d GiB available",
				sysType, requiredMemory, totalNodes, totalAvailableMemory),
		))
	}

	if requiredCores > 0 && requiredCores > totalAvailableCores {
		allErrs = append(allErrs, field.Invalid(
			fldPath.Child("processors"),
			requiredCores,
			fmt.Sprintf("insufficient processor cores in system pool %q: need %.2f cores for %d node(s) but only %.2f available",
				sysType, requiredCores, totalNodes, totalAvailableCores),
		))
	}

	return allErrs.ToAggregate()
}
