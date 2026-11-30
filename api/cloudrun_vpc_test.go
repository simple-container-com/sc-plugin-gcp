// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"reflect"
	"strings"
	"testing"
)

func TestCloudRunVpcAccess_Resolve(t *testing.T) {
	cases := []struct {
		name string
		in   CloudRunVpcAccess
		want CloudRunVpcInterface
	}{
		{
			name: "names resolve in the service project, egress defaults to private ranges",
			in:   CloudRunVpcAccess{Network: "vpc-main", Subnetwork: "run-euw1"},
			want: CloudRunVpcInterface{
				Network:    "projects/svc-proj/global/networks/vpc-main",
				Subnetwork: "projects/svc-proj/regions/europe-west1/subnetworks/run-euw1",
				Egress:     CloudRunVpcEgressPrivateRangesOnly,
				Project:    "svc-proj",
			},
		},
		{
			name: "subnetwork only leaves network to Cloud Run",
			in:   CloudRunVpcAccess{Subnetwork: "run-euw1", Egress: "all_traffic", NetworkTags: []string{"cr", "cr", "db-client"}},
			want: CloudRunVpcInterface{
				Subnetwork: "projects/svc-proj/regions/europe-west1/subnetworks/run-euw1",
				Egress:     CloudRunVpcEgressAllTraffic,
				Tags:       []string{"cr", "db-client"},
				Project:    "svc-proj",
			},
		},
		{
			name: "self-links; bare subnetwork follows the network's host project",
			in:   CloudRunVpcAccess{Network: "https://www.googleapis.com/compute/v1/projects/host-proj/global/networks/shared", Subnetwork: "run-euw1"},
			want: CloudRunVpcInterface{
				Network:    "projects/host-proj/global/networks/shared",
				Subnetwork: "projects/host-proj/regions/europe-west1/subnetworks/run-euw1",
				Egress:     CloudRunVpcEgressPrivateRangesOnly,
				Project:    "host-proj",
			},
		},
		{
			name: "full subnetwork path decides the network project",
			in:   CloudRunVpcAccess{Network: "shared", Subnetwork: "projects/host-proj/regions/europe-west1/subnetworks/run-euw1"},
			want: CloudRunVpcInterface{
				Network:    "projects/host-proj/global/networks/shared",
				Subnetwork: "projects/host-proj/regions/europe-west1/subnetworks/run-euw1",
				Egress:     CloudRunVpcEgressPrivateRangesOnly,
				Project:    "host-proj",
			},
		},
	}
	for _, c := range cases {
		got, err := c.in.Resolve("svc-proj", "europe-west1")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !reflect.DeepEqual(*got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, *got, c.want)
		}
	}
}

func TestCloudRunVpcAccess_Rejects(t *testing.T) {
	cases := []struct {
		name string
		in   CloudRunVpcAccess
		want string
	}{
		{"bad egress", CloudRunVpcAccess{Subnetwork: "s", Egress: "PRIVATE"}, "vpcAccess.egress"},
		{"connector-era egress spelling", CloudRunVpcAccess{Subnetwork: "s", Egress: "private-ranges-only"}, "vpcAccess.egress"},
		{"missing subnetwork", CloudRunVpcAccess{Network: "vpc"}, "vpcAccess.subnetwork is required"},
		{"blank subnetwork", CloudRunVpcAccess{Network: "vpc", Subnetwork: "  "}, "vpcAccess.subnetwork is required"},
		{"malformed network", CloudRunVpcAccess{Network: "projects/p/networks/vpc", Subnetwork: "s"}, "vpcAccess.network"},
		{"upper-case name", CloudRunVpcAccess{Subnetwork: "Run_Subnet"}, "vpcAccess.subnetwork"},
		{"connector path is not a subnetwork", CloudRunVpcAccess{Subnetwork: "projects/proj-1/locations/europe-west1/connectors/c"}, "vpcAccess.subnetwork"},
		{"bad tag", CloudRunVpcAccess{Subnetwork: "s", NetworkTags: []string{"Bad Tag"}}, "vpcAccess.networkTags"},
		{"subnetwork in another region", CloudRunVpcAccess{Subnetwork: "projects/svc-proj/regions/us-central1/subnetworks/s"}, "region \"us-central1\""},
		{"network and subnetwork in different projects", CloudRunVpcAccess{
			Network:    "projects/host-a/global/networks/vpc",
			Subnetwork: "projects/host-b/regions/europe-west1/subnetworks/s",
		}, "differs from network project"},
	}
	for _, c := range cases {
		_, err := c.in.Resolve("svc-proj", "europe-west1")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want error containing %q, got %v", c.name, c.want, err)
		}
	}
}

func TestCloudRunExtras_ValidatesVpcAccess(t *testing.T) {
	e := CloudRunExtras{VpcAccess: &CloudRunVpcAccess{Network: "vpc", Egress: "ALL_TRAFFIC"}}
	if err := e.Validate(); err == nil || !strings.Contains(err.Error(), "subnetwork is required") {
		t.Fatalf("want missing subnetwork rejected, got %v", err)
	}
	if err := (&CloudRunExtras{}).Validate(); err != nil {
		t.Fatalf("absent vpcAccess must validate: %v", err)
	}
}
