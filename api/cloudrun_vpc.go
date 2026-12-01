// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"regexp"
	"strings"

	"github.com/pkg/errors"
)

// Direct VPC egress values (Cloud Run v2 template.vpcAccess.egress).
const (
	CloudRunVpcEgressPrivateRangesOnly = "PRIVATE_RANGES_ONLY"
	CloudRunVpcEgressAllTraffic        = "ALL_TRAFFIC"
)

// CloudRunVpcAccess sends a service's egress into a VPC through Direct VPC
// egress (template.vpcAccess.networkInterfaces, no Serverless VPC Access
// connector). Set on the template (every service of it) or per service in
// cloudExtras / the Component cloudrun block; the per-service block replaces
// the template one as a whole.
//
// Network and Subnetwork take a bare name (resolved in the service project,
// or in the project of the other field when that one is a full path) or a
// path: projects/P/global/networks/N, projects/P/regions/R/subnetworks/S,
// optionally prefixed with https://www.googleapis.com/compute/v1/.
type CloudRunVpcAccess struct {
	Network     string   `json:"network,omitempty" yaml:"network,omitempty"`
	Subnetwork  string   `json:"subnetwork,omitempty" yaml:"subnetwork,omitempty"`
	Egress      string   `json:"egress,omitempty" yaml:"egress,omitempty"`
	NetworkTags []string `json:"networkTags,omitempty" yaml:"networkTags,omitempty"`
}

// CloudRunVpcInterface is a CloudRunVpcAccess resolved against the service
// project and region.
type CloudRunVpcInterface struct {
	// Network is projects/P/global/networks/N, or empty when only the
	// subnetwork was given (Cloud Run looks the network up from it).
	Network    string
	Subnetwork string
	Egress     string
	Tags       []string
	// Project owns the subnetwork; it differs from the service project on a
	// shared VPC.
	Project string
}

const computeURLPrefix = `(?:https://(?:www|compute)\.googleapis\.com/compute/(?:v1|beta)/)?`

var (
	gceNameRe       = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	networkPathRe   = regexp.MustCompile(`^` + computeURLPrefix + `projects/([^/]+)/global/networks/([^/]+)$`)
	subnetPathRe    = regexp.MustCompile(`^` + computeURLPrefix + `projects/([^/]+)/regions/([^/]+)/subnetworks/([^/]+)$`)
	gcpProjectIDRe  = regexp.MustCompile(`^[a-z][-a-z0-9.:]{4,61}[a-z0-9]$`)
	gcpRegionNameRe = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
)

// EgressValue is the Cloud Run v2 egress enum, PRIVATE_RANGES_ONLY when unset.
func (v *CloudRunVpcAccess) EgressValue() (string, error) {
	switch e := strings.ToUpper(strings.TrimSpace(v.Egress)); e {
	case "":
		return CloudRunVpcEgressPrivateRangesOnly, nil
	case CloudRunVpcEgressPrivateRangesOnly, CloudRunVpcEgressAllTraffic:
		return e, nil
	default:
		return "", errors.Errorf("cloudrun vpcAccess.egress %q: want %s or %s", v.Egress, CloudRunVpcEgressPrivateRangesOnly, CloudRunVpcEgressAllTraffic)
	}
}

// Validate checks what can be checked without the service project and region.
func (v *CloudRunVpcAccess) Validate() error {
	if v == nil {
		return nil
	}
	if _, err := v.EgressValue(); err != nil {
		return err
	}
	if strings.TrimSpace(v.Subnetwork) == "" {
		return errors.New("cloudrun vpcAccess.subnetwork is required (Direct VPC egress takes its IPs from a subnetwork in the service region)")
	}
	if _, _, err := parseNetwork(v.Network); err != nil {
		return err
	}
	if _, _, _, err := parseSubnetwork(v.Subnetwork); err != nil {
		return err
	}
	for _, t := range v.NetworkTags {
		if !gceNameRe.MatchString(t) {
			return errors.Errorf("cloudrun vpcAccess.networkTags %q: want 1..63 chars of [a-z0-9-], starting with a letter", t)
		}
	}
	return nil
}

// Resolve turns names into full paths in project and checks the subnetwork
// is in region and in the same project as the network.
func (v *CloudRunVpcAccess) Resolve(project, region string) (*CloudRunVpcInterface, error) {
	if err := v.Validate(); err != nil {
		return nil, err
	}
	egress, _ := v.EgressValue()
	netProject, netName, _ := parseNetwork(v.Network)
	subProject, subRegion, subName, _ := parseSubnetwork(v.Subnetwork)
	if netProject != "" && subProject != "" && netProject != subProject {
		return nil, errors.Errorf("cloudrun vpcAccess: subnetwork project %q differs from network project %q", subProject, netProject)
	}
	host := subProject
	if host == "" {
		host = netProject
	}
	if host == "" {
		host = project
	}
	if host == "" {
		return nil, errors.New("cloudrun vpcAccess: no project to resolve network names in (template projectId is empty)")
	}
	if subRegion != "" && subRegion != region {
		return nil, errors.Errorf("cloudrun vpcAccess.subnetwork %q is in region %q, the service runs in %q (Direct VPC egress needs a subnetwork in the service region)", v.Subnetwork, subRegion, region)
	}
	out := &CloudRunVpcInterface{
		Subnetwork: "projects/" + host + "/regions/" + region + "/subnetworks/" + subName,
		Egress:     egress,
		Project:    host,
	}
	if netName != "" {
		out.Network = "projects/" + host + "/global/networks/" + netName
	}
	seen := map[string]bool{}
	for _, t := range v.NetworkTags {
		if !seen[t] {
			seen[t] = true
			out.Tags = append(out.Tags, t)
		}
	}
	return out, nil
}

// parseNetwork returns (project, name); project is empty for a bare name and
// both are empty for an empty value.
func parseNetwork(s string) (string, string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", nil
	}
	if gceNameRe.MatchString(s) {
		return "", s, nil
	}
	m := networkPathRe.FindStringSubmatch(s)
	if m == nil || !gcpProjectIDRe.MatchString(m[1]) || !gceNameRe.MatchString(m[2]) {
		return "", "", errors.Errorf("cloudrun vpcAccess.network %q: want a network name or projects/PROJECT/global/networks/NAME", s)
	}
	return m[1], m[2], nil
}

// parseSubnetwork returns (project, region, name); project and region are
// empty for a bare name.
func parseSubnetwork(s string) (string, string, string, error) {
	s = strings.TrimSpace(s)
	if gceNameRe.MatchString(s) {
		return "", "", s, nil
	}
	m := subnetPathRe.FindStringSubmatch(s)
	if m == nil || !gcpProjectIDRe.MatchString(m[1]) || !gcpRegionNameRe.MatchString(m[2]) || !gceNameRe.MatchString(m[3]) {
		return "", "", "", errors.Errorf("cloudrun vpcAccess.subnetwork %q: want a subnetwork name or projects/PROJECT/regions/REGION/subnetworks/NAME", s)
	}
	return m[1], m[2], m[3], nil
}
