// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"fmt"

	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/projects"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/serviceaccount"
	sdkK8s "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	v1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/util"
)

type PostgresDBInstanceArgs struct {
	Project      string
	InstanceName string
	Region       string
}

type CloudSQLAccount struct {
	ServiceAccount *serviceaccount.Account
	// ServiceAccountKey and CredentialsSecrets are nil with Workload Identity.
	ServiceAccountKey  *serviceaccount.Key
	CredentialsSecrets sdk.StringMap
}

func NewCloudSQLAccount(ctx *sdk.Context, name string, dbInstance PostgresDBInstanceArgs, provider *gcp.Provider, workloadIdentity bool, opts ...sdk.ResourceOption) (*CloudSQLAccount, error) {
	accountName := util.SanitizeGCPServiceAccountName(name)

	opts = append(opts, sdk.Provider(provider))
	serviceAccount, err := serviceaccount.NewAccount(ctx, accountName, &serviceaccount.AccountArgs{
		AccountId:   sdk.String(accountName),
		Project:     sdk.String(dbInstance.Project),
		Description: sdk.String(fmt.Sprintf("Service account to access database %s", dbInstance.InstanceName)),
		DisplayName: sdk.String(fmt.Sprintf("%s-service-account", name)),
	}, opts...)
	if err != nil {
		return nil, err
	}

	opts = append(opts, sdk.Parent(serviceAccount))
	if workloadIdentity {
		if _, err := projects.NewIAMMember(ctx, fmt.Sprintf("%s-iam", accountName), &projects.IAMMemberArgs{
			Project: sdk.String(dbInstance.Project),
			Member:  serviceAccount.Member,
			Role:    sdk.String("roles/cloudsql.client"),
		}, opts...); err != nil {
			return nil, err
		}
		return &CloudSQLAccount{ServiceAccount: serviceAccount}, nil
	}
	serviceAccountKey, err := serviceaccount.NewKey(ctx, fmt.Sprintf("%s-key", accountName), &serviceaccount.KeyArgs{
		ServiceAccountId: serviceAccount.AccountId,
	}, opts...)
	if err != nil {
		return nil, err
	}

	_, err = projects.NewIAMMember(ctx, fmt.Sprintf("%s-iam", accountName), &projects.IAMMemberArgs{
		Project: sdk.String(dbInstance.Project),
		Member:  serviceAccount.Member,
		Role:    sdk.String("roles/cloudsql.client"),
	}, opts...)
	if err != nil {
		return nil, err
	}

	credentialsSecrets := sdk.StringMap{
		"credentials.json": serviceAccountKey.PrivateKey,
	}

	return &CloudSQLAccount{
		ServiceAccount:     serviceAccount,
		ServiceAccountKey:  serviceAccountKey,
		CredentialsSecrets: credentialsSecrets,
	}, nil
}

type CloudSQLProxyArgs struct {
	Name         string
	DBInstance   PostgresDBInstanceArgs
	GcpProvider  *gcp.Provider
	KubeProvider *sdkK8s.Provider
	Metadata     *metav1.ObjectMetaArgs
	// PrivateIp makes the proxy dial the instance's private IP (--private-ip)
	// instead of the public endpoint.
	PrivateIp bool
	// WorkloadIdentity authenticates the proxy as a Kubernetes service account
	// bound to the Google one, with no key and no credentials Secret.
	WorkloadIdentity bool
}

type CloudSQLProxy struct {
	extraDeps      []sdk.Resource
	ProxyContainer sdk.Output
	Account        *CloudSQLAccount
	Name           string
	// SqlProxySecret is nil with Workload Identity.
	SqlProxySecret *v1.Secret
	// KubeServiceAccount is set only with Workload Identity; pods running the
	// proxy must use it as their serviceAccountName.
	KubeServiceAccount *v1.ServiceAccount
}

// Dependencies are the resources a pod running the proxy must wait for.
func (p *CloudSQLProxy) Dependencies() []sdk.Resource {
	var deps []sdk.Resource
	if p.Account != nil && p.Account.ServiceAccountKey != nil {
		deps = append(deps, p.Account.ServiceAccountKey)
	}
	if p.SqlProxySecret != nil {
		deps = append(deps, p.SqlProxySecret)
	}
	if p.KubeServiceAccount != nil {
		deps = append(deps, p.KubeServiceAccount)
	}
	return append(deps, p.extraDeps...)
}

// workloadIdentityMember is the IAM member GKE Workload Identity maps a
// Kubernetes service account to.
func workloadIdentityMember(project, namespace, ksa string) string {
	return fmt.Sprintf("serviceAccount:%s.svc.id.goog[%s/%s]", project, namespace, ksa)
}

const gkeWorkloadIdentityAnnotation = "iam.gke.io/gcp-service-account"

func NewCloudsqlProxy(ctx *sdk.Context, args CloudSQLProxyArgs, opts ...sdk.ResourceOption) (*CloudSQLProxy, error) {
	account, err := NewCloudSQLAccount(ctx, args.Name, args.DBInstance, args.GcpProvider, args.WorkloadIdentity, opts...)
	if err != nil {
		return nil, err
	}

	if args.WorkloadIdentity {
		return newWorkloadIdentityProxy(ctx, args, account, opts...)
	}

	opts = append(opts, sdk.Provider(args.KubeProvider))
	// args.Metadata.Namespace is the live Namespace.Metadata.Name() Output, threaded
	// through by compute_proc.go (preprocessor uses kubeArgs.NamespaceNameOutput,
	// postprocessor uses sc.Namespace). That means this Secret automatically lands
	// in the same k8s namespace as the consuming pod under both fresh deploys (isolated
	// name) and migrated stacks where #255's IgnoreChanges("metadata.name") keeps the
	// Namespace parent-shared — no IgnoreChanges needed here.
	secretName := util.SanitizeK8sResourceName(args.Name + "-creds")
	sqlProxySecret, err := v1.NewSecret(ctx, secretName, &v1.SecretArgs{
		Metadata: args.Metadata,
		Data:     account.CredentialsSecrets,
	}, opts...)
	if err != nil {
		return nil, err
	}

	proxyContainer := cloudsqlProxyContainer(sqlProxySecret, args.DBInstance, args.PrivateIp)

	return &CloudSQLProxy{
		ProxyContainer: proxyContainer,
		Account:        account,
		Name:           args.Name,
		SqlProxySecret: sqlProxySecret,
	}, nil
}

func newWorkloadIdentityProxy(ctx *sdk.Context, args CloudSQLProxyArgs, account *CloudSQLAccount, opts ...sdk.ResourceOption) (*CloudSQLProxy, error) {
	ksaName := util.SanitizeK8sResourceName(args.Name)
	meta := &metav1.ObjectMetaArgs{Name: sdk.String(ksaName)}
	if args.Metadata != nil {
		meta.Namespace = args.Metadata.Namespace
		meta.Labels = args.Metadata.Labels
	}
	meta.Annotations = sdk.StringMap{gkeWorkloadIdentityAnnotation: account.ServiceAccount.Email}
	ksa, err := v1.NewServiceAccount(ctx, ksaName+"-ksa", &v1.ServiceAccountArgs{
		Metadata:                     meta,
		AutomountServiceAccountToken: sdk.Bool(true),
	}, append(opts, sdk.Provider(args.KubeProvider))...)
	if err != nil {
		return nil, err
	}
	member := sdk.All(ksa.Metadata.Namespace(), ksa.Metadata.Name()).ApplyT(func(all []any) string {
		return workloadIdentityMember(args.DBInstance.Project, lo.FromPtr(all[0].(*string)), lo.FromPtr(all[1].(*string)))
	}).(sdk.StringOutput)
	binding, err := serviceaccount.NewIAMMember(ctx, ksaName+"-wi", &serviceaccount.IAMMemberArgs{
		ServiceAccountId: account.ServiceAccount.Name,
		Role:             sdk.String("roles/iam.workloadIdentityUser"),
		Member:           member,
	}, append(opts, sdk.Provider(args.GcpProvider))...)
	if err != nil {
		return nil, err
	}
	container := sdk.All(args.DBInstance.Project, args.DBInstance.Region, args.DBInstance.InstanceName).ApplyT(func(all []any) v1.ContainerArgs {
		return cloudsqlProxyContainerArgs("", all[0].(string), all[1].(string), all[2].(string), args.PrivateIp)
	}).(v1.ContainerOutput)
	return &CloudSQLProxy{
		ProxyContainer:     container,
		Account:            account,
		Name:               args.Name,
		KubeServiceAccount: ksa,
		extraDeps:          []sdk.Resource{binding},
	}, nil
}

// cloudSQLProxyHealthPort is the port the proxy's built-in health-check HTTP server
// listens on (--health-check). Its /startup endpoint backs the startup probe that
// gates the app containers.
const cloudSQLProxyHealthPort = 9090

// cloudsqlProxyHost is where the proxy listens and what consumers are told to
// dial. Not "localhost": that can resolve to ::1, which the proxy doesn't serve.
const cloudsqlProxyHost = "127.0.0.1"

func cloudsqlProxyContainer(credsSecret *v1.Secret, dbInstance PostgresDBInstanceArgs, privateIp bool) sdk.Output {
	return sdk.All(credsSecret.Metadata.Name(), dbInstance.Project, dbInstance.Region, dbInstance.InstanceName).ApplyT(func(all []interface{}) v1.ContainerArgs {
		secretName := all[0].(*string)
		project := all[1].(string)
		region := all[2].(string)
		instanceName := all[3].(string)
		return cloudsqlProxyContainerArgs(lo.FromPtr(secretName), project, region, instanceName, privateIp)
	}).(v1.ContainerOutput)
}

// cloudsqlProxyCommandArgs returns the proxy entrypoint, with its health server enabled
// for the native-sidecar probes.
// An empty keyFile means ambient credentials (Workload Identity).
func cloudsqlProxyCommandArgs(project, region, instanceName string, privateIp bool, keyFile string) (string, []string) {
	args := []string{
		// Loopback: only the pod's own containers use the proxy. The health
		// server below stays on 0.0.0.0, the kubelet probes the pod IP.
		"--address",
		cloudsqlProxyHost,
		"--structured-logs",
	}
	if privateIp {
		args = append(args, "--private-ip")
	}
	if keyFile != "" {
		args = append(args, "--credentials-file="+keyFile)
	}
	args = append(
		args,
		fmt.Sprintf("%s:%s:%s", project, region, instanceName),
		// The kubelet SIGTERMs a native sidecar once the main containers exit;
		// exit 0 keeps a finished db-user-init Job from showing a failed container.
		"--exit-zero-on-sigterm",
		"--http-address=0.0.0.0",
		fmt.Sprintf("--http-port=%d", cloudSQLProxyHealthPort),
		"--health-check",
	)
	return "/cloud-sql-proxy", args
}

// cloudsqlProxyContainerArgs builds the proxy as a native sidecar (RestartPolicy: Always
// + startup probe), so the containers that use it don't start before it is listening. The
// same container serves the app pods and the db-user-init Job: a native sidecar does not
// keep a Job from completing, the kubelet stops it once the main container exits.
// An empty secretName builds the keyless (Workload Identity) container.
func cloudsqlProxyContainerArgs(secretName, project, region, instanceName string, privateIp bool) v1.ContainerArgs {
	keyFile := ""
	if secretName != "" {
		keyFile = "/var/run/secrets/cloudsql/credentials.json"
	}
	command, args := cloudsqlProxyCommandArgs(project, region, instanceName, privateIp, keyFile)

	container := v1.ContainerArgs{
		Name:    sdk.String("cloudsql-proxy"),
		Image:   sdk.String("gcr.io/cloud-sql-connectors/cloud-sql-proxy:2.8.1-alpine"),
		Command: sdk.StringArray{sdk.String(command)},
		Args:    sdk.ToStringArray(args),
		SecurityContext: &v1.SecurityContextArgs{
			RunAsNonRoot: sdk.Bool(true),
		},
		Resources: &v1.ResourceRequirementsArgs{
			Limits: sdk.StringMap{
				"memory": sdk.String("300Mi"),
				"cpu":    sdk.String("300m"),
			},
			Requests: sdk.StringMap{
				"memory": sdk.String("200Mi"),
				// 100m (was 50m): at 50m the proxy's health server starves under
				// node CPU pressure and readiness probes time out.
				"cpu": sdk.String("100m"),
			},
		},
	}
	if secretName != "" {
		container.VolumeMounts = v1.VolumeMountArray{
			&v1.VolumeMountArgs{
				Name:      sdk.String(secretName),
				MountPath: sdk.String("/var/run/secrets/cloudsql"),
				ReadOnly:  sdk.Bool(true),
			},
		}
	}

	container.RestartPolicy = sdk.String("Always")
	container.Ports = v1.ContainerPortArray{
		&v1.ContainerPortArgs{
			Name:          sdk.String("csql-hc"),
			ContainerPort: sdk.Int(cloudSQLProxyHealthPort),
		},
	}
	container.StartupProbe = &v1.ProbeArgs{
		HttpGet: v1.HTTPGetActionArgs{
			Path: sdk.String("/startup"),
			Port: sdk.String("csql-hc"),
		},
		// Startup keeps the tight 3s timeout deliberately: nothing is connected
		// yet, and the 30-failure budget already absorbs slow cold starts.
		PeriodSeconds:    sdk.IntPtr(2),
		TimeoutSeconds:   sdk.IntPtr(3),
		FailureThreshold: sdk.IntPtr(30),
	}
	// Sidecar readiness GATES POD READINESS (KEP-753): three consecutive
	// failures drop the whole pod from Service endpoints. timeout 10s (was 3s):
	// with a 50m-CPU-request sidecar the health server starves under node
	// pressure (observed at the previous 50m request) and 3s timeouts flap
	// pods out of rotation; combined with
	// Autopilot node consolidation this can leave a Service with zero ready
	// pods.
	// /readiness stays (unlike /liveness it verifies instance connectivity
	// and connection capacity; /liveness returns 200 whenever the health
	// server responds at all).
	container.ReadinessProbe = &v1.ProbeArgs{
		HttpGet: v1.HTTPGetActionArgs{
			Path: sdk.String("/readiness"),
			Port: sdk.String("csql-hc"),
		},
		PeriodSeconds:    sdk.IntPtr(10),
		TimeoutSeconds:   sdk.IntPtr(10),
		FailureThreshold: sdk.IntPtr(3),
	}
	// Liveness recovers a proxy that passed startup and then hung (deadlock /
	// pool exhaustion / partial-OOM), where the process stays alive but app DB
	// calls to localhost:5432 fail. /liveness is already served by --health-check.
	// kubelet defers liveness until the startup probe succeeds, so no InitialDelay is needed.
	container.LivenessProbe = &v1.ProbeArgs{
		HttpGet: v1.HTTPGetActionArgs{
			Path: sdk.String("/liveness"),
			Port: sdk.String("csql-hc"),
		},
		PeriodSeconds: sdk.IntPtr(10),
		// Same 10s budget as readiness: /liveness is served by the same health
		// server, and under the exact starvation the readiness change tolerates,
		// a 3s liveness timeout would RESTART the sidecar (dropping every live
		// DB connection) — strictly worse than an endpoint drop. A genuinely
		// hung process still fails a 10s timeout, so deadlock recovery holds.
		TimeoutSeconds:   sdk.IntPtr(10),
		FailureThreshold: sdk.IntPtr(3),
	}
	return container
}
