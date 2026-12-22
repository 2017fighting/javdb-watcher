package appapi

import "net/url"

// Identity is the set of eight public parameters every App API request must
// carry. Omitting any one returns ParameterInvalid.
type Identity struct {
	AppChannel       string
	AppVersion       string
	AppVersionNumber string
	Platform         string
	SystemVersion    string
	DeviceModel      string
	DeviceName       string
	DeviceUUID       string
}

// DefaultIdentity returns values accepted by the upstream validators.
func DefaultIdentity() Identity {
	return Identity{
		AppChannel:       "official",
		AppVersion:       "1.9.44",
		AppVersionNumber: "10944",
		Platform:         "android",
		SystemVersion:    "13",
		DeviceModel:      "Pixel 6",
		DeviceName:       "Pixel",
		DeviceUUID:       "11111111-2222-3333-4444-555555555555",
	}
}

// values renders the identity as query/form values.
func (id Identity) values() url.Values {
	return url.Values{
		"app_channel":        {id.AppChannel},
		"app_version":        {id.AppVersion},
		"app_version_number": {id.AppVersionNumber},
		"platform":           {id.Platform},
		"system_version":     {id.SystemVersion},
		"device_model":       {id.DeviceModel},
		"device_name":        {id.DeviceName},
		"device_uuid":        {id.DeviceUUID},
	}
}

// userAgent is the App API User-Agent.
const userAgent = "Dart/3.14 (dart:io)"
