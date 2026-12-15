package main

import (
	"time"

	model "github.com/goharbormaster/harbormaster/pkg/plugins"
)

// Fallback defaults for the operator-editable plugin settings below
// (Settings → Drydocks). Values come from PluginConfig.Settings at
// Init; these constants apply when a setting is unset or invalid.
const (
	defaultAuthURL            = "https://127.0.0.1:5000/v3"
	defaultDomainName         = "Default"
	defaultOperationTimeout   = 5 * time.Minute
	defaultIPLookupTimeout    = 2 * time.Minute
	defaultIPPollInterval     = 3 * time.Second
	defaultServerPollInterval = 5 * time.Second
)

var ConnectionSchema = []model.ConnFieldSchema{
	{
		Key:         "authURL",
		Hint:        "Keystone v3 endpoint URL of your OpenStack cloud (e.g. https://cloud.example.com:5000/v3).",
		Label:       "Keystone auth URL",
		Labels:      map[string]string{"en": "Keystone auth URL"},
		Type:        "text",
		Placeholder: defaultAuthURL,
		Default:     defaultAuthURL,
		Required:    true,
	},
	{
		Key:         "username",
		Hint:        "Account name for API sign-in (needs VM provisioning rights).",
		Label:       "Username",
		Labels:      map[string]string{"en": "Username"},
		Type:        "text",
		Placeholder: "admin",
		Required:    true,
	},
	{
		Key:         "password",
		Hint:        "Password for the account above (stored write-only, never shown back).",
		Label:       "Password",
		Labels:      map[string]string{"en": "Password"},
		Type:        "password",
		Placeholder: "Keystone password",
		Required:    true,
	},
	{
		Key:         "projectName",
		Hint:        "Keystone project to provision in (empty = the user's default project).",
		Label:       "Project name",
		Labels:      map[string]string{"en": "Project name"},
		Type:        "text",
		Placeholder: "defaults to the username",
	},
	{
		Key:         "userDomainName",
		Hint:        "Keystone user domain name (usually Default).",
		Label:       "User domain",
		Labels:      map[string]string{"en": "User domain"},
		Type:        "text",
		Placeholder: defaultDomainName,
		Default:     defaultDomainName,
	},
	{
		Key:         "projectDomainName",
		Hint:        "Keystone project domain name (usually Default).",
		Label:       "Project domain",
		Labels:      map[string]string{"en": "Project domain"},
		Type:        "text",
		Placeholder: defaultDomainName,
		Default:     defaultDomainName,
	},
	{
		Key:         "region",
		Hint:        "Preferred service catalog region (empty = any region).",
		Label:       "Region",
		Labels:      map[string]string{"en": "Region"},
		Type:        "text",
		Placeholder: "e.g. RegionOne (empty = any)",
	},
}

// SettingsSchema declares plugin settings editable in
// Settings → Drydocks (delivered via PluginConfig.Settings at Init).
var SettingsSchema = []model.SettingsFieldSchema{
	{
		Key:          "operationTimeoutSeconds",
		Hint:         "Per-operation API timeout in seconds (create/start/stop/delete and status polling). Raise it on slow networks.",
		Label:        "Operation timeout (seconds)",
		Labels:       map[string]string{"en": "Operation timeout (seconds)"},
		Type:         "number",
		Placeholder:  "300",
		Default:      "300",
		Description:  "Per-operation OpenStack API timeout (create/delete/power, server status polling).",
		Descriptions: map[string]string{"en": "Per-operation OpenStack API timeout (create/delete/power, server status polling)."},
	},
	{
		Key:          "ipLookupTimeoutSeconds",
		Hint:         "How long to wait for the VM IP address to appear after boot, in seconds.",
		Label:        "IP lookup timeout (seconds)",
		Labels:       map[string]string{"en": "IP lookup timeout (seconds)"},
		Type:         "number",
		Placeholder:  "120",
		Default:      "120",
		Description:  "Overall budget for GetVMIP while waiting for the server's IP address.",
		Descriptions: map[string]string{"en": "Overall budget for GetVMIP while waiting for the server's IP address."},
	},
	{
		Key:          "ipPollIntervalSeconds",
		Hint:         "Delay between IP address polls while waiting for the VM to report an address, in seconds.",
		Label:        "IP poll interval (seconds)",
		Labels:       map[string]string{"en": "IP poll interval (seconds)"},
		Type:         "number",
		Placeholder:  "3",
		Default:      "3",
		Description:  "Delay between server polls during IP lookup.",
		Descriptions: map[string]string{"en": "Delay between server polls during IP lookup."},
	},
}

// AdditionalSchema declares deployment-wide additional fields.
var AdditionalSchema = []model.AdditionalFieldSchema{
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "image",
			Hint:        "Glance image ID or name used when the deploy template is empty.",
			Label:       "Fallback image",
			Labels:      map[string]string{"en": "Fallback image"},
			Type:        "text",
			Placeholder: "Glance image ID or name (used when the deploy form sets no template)",
		},
	},
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "flavor",
			Hint:        "Flavor ID or name to pin (empty = smallest fitting the pool CPU/RAM).",
			Label:       "Flavor",
			Labels:      map[string]string{"en": "Flavor"},
			Type:        "text",
			Placeholder: "Flavor ID or name (empty = smallest fitting CPU/RAM)",
		},
	},
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "networks",
			Hint:        "Neutron networks, one per row \u2014 servers rotate round-robin across them by node number.",
			Label:       "Networks",
			Labels:      map[string]string{"en": "Networks"},
			Type:        "stringlist",
			Placeholder: "Neutron network ID or name — click Add for more (nodes round-robin across them)",
		},
	},
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "availabilityZones",
			Hint:        "Nova availability zones, one per row \u2014 servers rotate round-robin across them by node number.",
			Label:       "Availability zones",
			Labels:      map[string]string{"en": "Availability zones"},
			Type:        "stringlist",
			Placeholder: "Availability zone, e.g. az1 — click Add for more (nodes round-robin across them)",
		},
	},
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "maxConcurrentVMOperations",
			Hint:        "How many VM operations this drydock may run in parallel (1 = sequential, safest on small hosts).",
			Label:       "Max concurrent VM operations",
			Labels:      map[string]string{"en": "Max concurrent VM operations"},
			Type:        "number",
			Placeholder: "1",
			Default:     "1",
		},
	},
}

// PerNodeSchema declares per-network/per-disk fields: the Neutron
// network a node's first interface attaches to (name or ID; overrides
// the deployment network) and explicit data-volume names.
var PerNodeSchema = []model.PerNodeFieldSchema{
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "network",
			Hint:        "Neutron network ID or name for this node's interface (overrides the deployment networks list).",
			Label:       "Network",
			Labels:      map[string]string{"en": "Network"},
			Type:        "text",
			Placeholder: "Neutron network ID or name (overrides deployment network)",
		},
		Target: model.PerNodeTargetNetwork,
	},
	{
		ConnFieldSchema: model.ConnFieldSchema{
			Key:         "volume",
			Hint:        "Existing Cinder volume name for this data disk (empty = create and attach a new volume).",
			Label:       "Volume name",
			Labels:      map[string]string{"en": "Volume name"},
			Type:        "text",
			Placeholder: "Cinder volume name for this data disk (optional)",
		},
		Target: model.PerNodeTargetDisk,
	},
}
