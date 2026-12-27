package box

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// imds_file.go: machines that are not EC2 (self-hosted hosts, Docker containers) have no IMDS, so their identity comes
// from a file instead. The file is JSON written by control when it starts the machine:
//
//	{"instanceId":"...","privateIp":"...","publicIp":"...","az":"fr-par-1","instanceType":"mac-m4",
//	 "userData":{"controlUrl":"https://...","boxId":"...","bootToken":"..."}}
//
// The rest of boxd goes through the IMDS interface and sees no difference; there is no spot reclaim, so that path always returns 404.

type fileIdentity struct {
	InstanceID   string          `json:"instanceId"`
	PrivateIP    string          `json:"privateIp"`
	PublicIP     string          `json:"publicIp"`
	AZ           string          `json:"az"`
	InstanceType string          `json:"instanceType"`
	UserData     json.RawMessage `json:"userData"`
}

type fileIMDS struct{ path string }

// NewFileIMDS serves identity and user-data from a JSON file, for machines without EC2 IMDS.
func NewFileIMDS(path string) IMDS { return &fileIMDS{path: path} }

func (f *fileIMDS) Get(_ context.Context, path string) (string, int, error) {
	raw, err := os.ReadFile(f.path)
	if err != nil {
		return "", 0, fmt.Errorf("identity file %s: %w", f.path, err)
	}
	var id fileIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		return "", 0, fmt.Errorf("identity file %s is not JSON: %w", f.path, err)
	}
	switch strings.TrimLeft(path, "/") {
	case "user-data":
		if len(id.UserData) == 0 {
			return "", http.StatusNotFound, nil
		}
		return string(id.UserData), http.StatusOK, nil
	case "meta-data/instance-id":
		return found(id.InstanceID)
	case "meta-data/local-ipv4":
		return found(id.PrivateIP)
	case "meta-data/public-ipv4":
		return found(id.PublicIP)
	case "meta-data/placement/availability-zone":
		return found(id.AZ)
	case "meta-data/instance-type":
		return found(id.InstanceType)
	}
	return "", http.StatusNotFound, nil
}

func found(v string) (string, int, error) {
	if v == "" {
		return "", http.StatusNotFound, nil
	}
	return v, http.StatusOK, nil
}
