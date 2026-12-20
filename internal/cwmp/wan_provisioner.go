package cwmp

import (
	"fmt"

	"github.com/raykavin/helix-acs/internal/datamodel"
	"github.com/raykavin/helix-acs/internal/schema"
	"github.com/raykavin/helix-acs/internal/task"
)

// buildGenericWANParams builds a flat SetParameterValues map for devices that
// provision/update WAN via a single RPC (WANProvisioningType == "set_params").
//
// It uses the mapper's PPPoE paths so the correct vendor-specific parameters
// are addressed. This covers generic TR-181 and TR-098 devices that have
// pre-existing WAN objects and only need username/password/VLAN written.
func buildGenericWANParams(p task.WANPayload, im datamodel.InstanceMap, mapper datamodel.Mapper) (map[string]string, error) {
	params := make(map[string]string)

	userPath := mapper.WANPPPoEUserPath()
	passPath := mapper.WANPPPoEPassPath()

	if userPath == "" || passPath == "" {
		return nil, fmt.Errorf("mapper has no PPPoE credential paths for this device")
	}

	if p.Username != "" {
		params[userPath] = p.Username
	}
	if p.Password != "" {
		params[passPath] = p.Password
	}

	if len(params) == 0 {
		return nil, fmt.Errorf("WAN generic provisioning: username or password is required")
	}

	return params, nil
}

// wanIPv6EnabledStr returns "1" when IPv6 is explicitly enabled, "0" otherwise.
// Used as a template variable in provision YAML flows.
func wanIPv6EnabledStr(p task.WANPayload) string {
	if p.IPv6Enabled != nil && *p.IPv6Enabled {
		return "1"
	}
	return "0"
}

// resolveWANIPMode returns the vendor-specific IP-mode string based on the
// IPv6 toggle and the driver config. Each driver defines:
//
//	wan_ip_mode    — value for IPv4-only (the default, used when toggle is off)
//	wan_ip_mode_v6 — value for dual-stack (used when toggle is on)
//
// When IPv6 is off, returns "" so the driver config default (wan_ip_mode) is
// used via the normal config→inputVar merge in NewProvisionExecutor.
// When IPv6 is on, returns the driver's wan_ip_mode_v6 value so it overrides
// the default.
func resolveWANIPMode(p task.WANPayload, drv *schema.DeviceDriver) string {
	if p.IPv6Enabled == nil || !*p.IPv6Enabled {
		return "" // let driver config default (wan_ip_mode) be used
	}
	if drv != nil && drv.Config != nil {
		if v, ok := drv.Config["wan_ip_mode_v6"]; ok {
			return v
		}
	}
	// Fallback for drivers that don't define wan_ip_mode_v6
	return ""
}
