// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"fmt"

	"github.com/pkg/errors"
	sdkK8s "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	batchv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/batch/v1"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	v1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/clouds/pulumi/kubernetes"
	"github.com/simple-container-com/api/pkg/util"
)

type CloudsqlInstanceType string

const (
	PostgreSQL CloudsqlInstanceType = "POSTGRES"
	MySQL      CloudsqlInstanceType = "MYSQL"
)

// initDbUserJobDeadlineSec bounds the whole Job. A proxy that never becomes
// ready (bad credentials, missing role, no route to the private IP) leaves the
// pod in Init:CrashLoopBackOff, which never counts against BackoffLimit.
const initDbUserJobDeadlineSec = 300

const defaultInitImage = "alpine:latest"

type CloudsqlDbUser struct {
	Database string
	Username string
}

type InitDbUserJobArgs struct {
	User           CloudsqlDbUser
	RootPassword   string
	DBInstance     PostgresDBInstanceArgs
	CloudSQLProxy  *CloudSQLProxy
	KubeProvider   *sdkK8s.Provider
	DBInstanceType CloudsqlInstanceType
	// Namespace is the live Namespace name Output, threaded from
	// SimpleContainerArgs.NamespaceNameOutput / SimpleContainer.Namespace via
	// compute_proc.go. Do not re-derive via kubernetes.GenerateNamespaceName —
	// that drifts from the actual k8s name on migrated stacks where #255's
	// IgnoreChanges("metadata.name") keeps the Namespace parent-shared.
	Namespace sdk.StringInput
	// InitImage overrides defaultInitImage. It must contain sh and psql.
	InitImage string
	Opts      []sdk.ResourceOption
}

type InitUserJob struct {
	Job sdk.Output
}

// initDbUserImageAndScript returns the Job's image and script. The default pair
// must stay byte-identical: a Job's pod template is immutable, so any change
// replaces the Job of every existing stack.
func initDbUserImageAndScript(initImage, database, username string) (string, string) {
	image, install := defaultInitImage, "apk add --no-cache postgresql-client;"
	if initImage != "" {
		image, install = initImage, "command -v psql;"
	}
	return image, fmt.Sprintf(`
set -e;
%s
psql -h %s -U postgres -d %s -c 'GRANT pg_read_all_data TO "%s";';
psql -h %s -U postgres -d %s -c 'GRANT pg_write_all_data TO "%s";';
            `, install, cloudsqlProxyHost, database, username, cloudsqlProxyHost, database, username)
}

func NewInitDbUserJob(ctx *sdk.Context, stackName string, args InitDbUserJobArgs) (*InitUserJob, error) {
	if args.DBInstanceType != PostgreSQL {
		return nil, errors.Errorf("db-user-init Job supports %s only, got %q", PostgreSQL, args.DBInstanceType)
	}
	// Sanitize stack name to comply with Kubernetes RFC 1123 requirements (no underscores)
	sanitizedStackName := kubernetes.SanitizeK8sName(stackName)
	jobName := util.TrimStringMiddle(fmt.Sprintf("%s-db-user-init", sanitizedStackName), 60, "-")
	jobCredsName := util.TrimStringMiddle(fmt.Sprintf("%s-creds", jobName), 60, "-")

	opts := args.Opts
	opts = append(opts, sdk.Provider(args.KubeProvider))

	// Secret creation
	jobCredsSecret, err := corev1.NewSecret(ctx, jobCredsName, &corev1.SecretArgs{
		Metadata: &v1.ObjectMetaArgs{
			Namespace: args.Namespace,
			Name:      sdk.String(jobCredsName),
		},
		StringData: sdk.StringMap{
			"PGPASSWORD": sdk.String(args.RootPassword),
			"MYSQL_PWD":  sdk.String(args.RootPassword),
		},
	}, opts...)
	if err != nil {
		return nil, err
	}
	// Job Container creation
	jobContainer := sdk.All(args.User.Database, args.User.Username).ApplyT(func(all []interface{}) corev1.ContainerArgs {
		database := all[0].(string)
		username := all[1].(string)

		image, initScript := initDbUserImageAndScript(args.InitImage, database, username)

		return corev1.ContainerArgs{
			Command: sdk.StringArray{
				sdk.String("sh"),
				sdk.String("-c"),
				sdk.String(initScript),
			},
			EnvFrom: corev1.EnvFromSourceArray{
				&corev1.EnvFromSourceArgs{
					SecretRef: &corev1.SecretEnvSourceArgs{
						Name: jobCredsSecret.Metadata.Name().Elem(),
					},
				},
			},
			Image: sdk.String(image),
			Name:  sdk.String("job"),
		}
	})

	cloudsqlProxy := args.CloudSQLProxy
	kubeProvider := args.KubeProvider
	namespace := args.Namespace

	var identityName sdk.StringPtrOutput
	if cloudsqlProxy.SqlProxySecret != nil {
		identityName = cloudsqlProxy.SqlProxySecret.Metadata.Name()
	} else {
		identityName = cloudsqlProxy.KubeServiceAccount.Metadata.Name()
	}
	workloadIdentity := cloudsqlProxy.SqlProxySecret == nil
	jobOut := sdk.All(identityName, jobContainer, cloudsqlProxy.ProxyContainer).ApplyT(func(args []any) (*batchv1.Job, error) {
		name := args[0].(*string)
		jobContainerArgs := args[1].(corev1.ContainerArgs)
		proxyContainerArgs := args[2].(corev1.ContainerArgs)
		podSpec := &corev1.PodSpecArgs{
			InitContainers: corev1.ContainerArray{proxyContainerArgs},
			Containers:     corev1.ContainerArray{jobContainerArgs},
			RestartPolicy:  sdk.String("Never"),
		}
		if workloadIdentity {
			podSpec.ServiceAccountName = sdk.StringPtrFromPtr(name)
		} else {
			podSpec.Volumes = corev1.VolumeArray{
				&corev1.VolumeArgs{
					Name: sdk.String(lo.FromPtr(name)),
					Secret: &corev1.SecretVolumeSourceArgs{
						SecretName: sdk.StringPtrFromPtr(name),
					},
				},
			}
		}

		// Job creation
		job, err := batchv1.NewJob(ctx, jobName, &batchv1.JobArgs{
			Metadata: &v1.ObjectMetaArgs{
				Name:      sdk.String(jobName),
				Namespace: namespace,
				Annotations: sdk.StringMap{
					"pulumi.com/patchForce": sdk.String("true"),
				},
			},
			Spec: &batchv1.JobSpecArgs{
				BackoffLimit:          sdk.Int(5),
				ActiveDeadlineSeconds: sdk.Int(initDbUserJobDeadlineSec),
				Template: &corev1.PodTemplateSpecArgs{
					Spec: podSpec,
				},
			},
		}, append(opts, sdk.Provider(kubeProvider))...)
		if err != nil {
			return nil, err
		}
		return job, nil
	})

	if err != nil {
		return nil, err
	}

	// Proxy Container creation
	return &InitUserJob{
		Job: jobOut,
	}, nil
}
