// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import "testing"

func TestCloudRunSchedule_Cron(t *testing.T) {
	for _, c := range []string{"*/5 * * * *", "0 9 * * MON-FRI", "0 0 1 JAN *", "15,45 1-5 ? * 0"} {
		s := CloudRunSchedule{Name: "tick", Cron: c, Path: "/x"}
		if err := s.Validate(); err != nil {
			t.Errorf("%q: want valid, got %v", c, err)
		}
	}
	for _, c := range []string{"@every 5 m a b", "foo bar baz qux quux", "* * * *", "a * * * *"} {
		s := CloudRunSchedule{Name: "tick", Cron: c, Path: "/x"}
		if err := s.Validate(); err == nil {
			t.Errorf("%q: want invalid", c)
		}
	}
}
