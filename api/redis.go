// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
)

const ResourceTypeRedis = "gcp-redis"

const (
	RedisTransitEncryptionServerAuthentication = "SERVER_AUTHENTICATION"
	RedisTransitEncryptionDisabled             = "DISABLED"
)

type RedisConfig struct {
	Credentials  `json:",inline" yaml:",inline"`
	Version      string            `json:"version" yaml:"version"`
	Project      string            `json:"project" yaml:"project"`
	MemorySizeGb int               `json:"memorySizeGb" yaml:"memorySizeGb"`
	RedisConfig  map[string]string `json:"redisConfig" yaml:"redisConfig"`
	Region       *string           `json:"region" yaml:"region"`

	// VPC Network Configuration
	AuthorizedNetwork *string `json:"authorizedNetwork,omitempty" yaml:"authorizedNetwork,omitempty"` // VPC network for Redis connectivity

	// AuthEnabled turns on Redis AUTH. Changed in place: host and data are kept,
	// but new connections need the password at once, so consumers fail to
	// reconnect until they are redeployed.
	AuthEnabled *bool `json:"authEnabled,omitempty" yaml:"authEnabled,omitempty"`
	// TransitEncryptionMode is SERVER_AUTHENTICATION (TLS) or DISABLED.
	// Changing it on an existing instance REPLACES the instance: the data is lost
	// and the host changes. Setting DISABLED where it was unset changes nothing.
	TransitEncryptionMode *string `json:"transitEncryptionMode,omitempty" yaml:"transitEncryptionMode,omitempty"`

	// Resource adoption fields
	Adopt      bool   `json:"adopt,omitempty" yaml:"adopt,omitempty"`
	InstanceId string `json:"instanceId,omitempty" yaml:"instanceId,omitempty"`
}

// Validate rejects values Memorystore would refuse only at deploy time.
func (c *RedisConfig) Validate() error {
	if m := c.TransitEncryptionMode; m != nil &&
		*m != RedisTransitEncryptionServerAuthentication && *m != RedisTransitEncryptionDisabled {
		return errors.Errorf("transitEncryptionMode must be %s or %s, got %q",
			RedisTransitEncryptionServerAuthentication, RedisTransitEncryptionDisabled, *m)
	}
	return nil
}

// UsesAuth reports whether clients must send a password.
func (c *RedisConfig) UsesAuth() bool { return lo.FromPtr(c.AuthEnabled) }

// UsesTLS reports whether clients must connect over TLS.
func (c *RedisConfig) UsesTLS() bool {
	return lo.FromPtr(c.TransitEncryptionMode) == RedisTransitEncryptionServerAuthentication
}

func RedisReadConfig(config *api.Config) (api.Config, error) {
	return api.ConvertConfig(config, &RedisConfig{})
}
