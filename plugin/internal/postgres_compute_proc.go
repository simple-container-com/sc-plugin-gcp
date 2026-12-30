// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"fmt"

	"github.com/pkg/errors"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/sql"
	sdkK8s "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	v1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi-random/sdk/v4/go/random"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"github.com/simple-container-com/api/pkg/clouds/pulumi/kubernetes"
	"github.com/simple-container-com/api/pkg/util"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func PostgresComputeProcessor(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, collector pApi.ComputeContextCollector, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	if params.ParentStack == nil {
		return nil, errors.Errorf("parent stack must not be nil for compute processor for %q", stack.Name)
	}

	pgCfg, ok := input.Descriptor.Config.Config.(*gcpApi.PostgresGcpCloudsqlConfig)
	if !ok {
		return nil, errors.Errorf("failed to convert postgresql config for %q", input.Descriptor.Type)
	}
	// Clients read the parent's config straight from server.yaml, so an invalid
	// one (proxyPrivateIp without privateNetwork) must fail here too, not only on
	// the parent's provision.
	if err := pgCfg.Validate(); err != nil {
		return nil, err
	}

	// For export lookups, always use the configuration-based name (what parent stack exports)
	configBasedName := toPostgresName(input, input.Descriptor.Name)

	// For actual database operations, use InstanceName when adopting existing resources
	var actualInstanceName string
	if pgCfg.Adopt && pgCfg.InstanceName != "" {
		actualInstanceName = pgCfg.InstanceName
		params.Log.Info(ctx.Context(), "Using actual instance name %q for adopted Postgres resource (config name: %q)", actualInstanceName, configBasedName)
	} else {
		actualInstanceName = configBasedName
		params.Log.Debug(ctx.Context(), "Using convention-based name %q for Postgres resource", actualInstanceName)
	}

	fullParentReference := params.ParentStack.FullReference
	suffix := lo.If(params.ParentStack.DependsOnResource != nil, "--"+lo.FromPtr(params.ParentStack.DependsOnResource).Name).Else("")

	var rootPassword string
	var err error

	// For adopted resources, try to get root password from configuration first
	if pgCfg.Adopt && pgCfg.RootPassword != "" {
		params.Log.Info(ctx.Context(), "Using root password from configuration for adopted Postgres instance %q", actualInstanceName)
		rootPassword = pgCfg.RootPassword
	} else {
		// For provisioned resources or adopted resources without config password, get from parent stack
		params.Log.Info(ctx.Context(), "Getting postgres root password for %q from parent stack %q (%q)", stack.Name, fullParentReference, suffix)
		rootPasswordExport := toPostgresRootPasswordExport(configBasedName) // Use config-based name for export lookup
		rootPassword, err = pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-cproc-rootpass", configBasedName, suffix), fullParentReference, rootPasswordExport, true)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get root password from parent stack for %q", configBasedName)
		}
	}

	if rootPassword == "" {
		return nil, errors.Errorf("failed to get root password (empty) for %q - check parent stack exports or configuration", actualInstanceName)
	}

	// TODO: move to provider init
	cloudresourcemanagerServiceName := fmt.Sprintf("projects/%s/services/cloudresourcemanager.googleapis.com", pgCfg.ProjectId)
	if err := enableServicesAPI(ctx.Context(), input.Descriptor.Config.Config, cloudresourcemanagerServiceName); err != nil {
		return nil, errors.Wrapf(err, "failed to enable %s", cloudresourcemanagerServiceName)
	}

	stackName := input.StackParams.StackName
	if pgCfg.UsersProvisionRuntime == nil {
		return nil, errors.Errorf("`usersProvisionRuntime` is not configured for %q in %q, so %q cannot consume it",
			input.Descriptor.Name, input.StackParams.Environment, stackName)
	}

	var kubeProvider *sdkK8s.Provider
	if pgCfg.UsersProvisionRuntime.Type == "gke" {
		clusterName := input.ToResName(pgCfg.UsersProvisionRuntime.ResourceName)
		outputName := toKubeconfigExport(clusterName)
		params.Log.Info(ctx.Context(), "Getting kubeconfig for %q from parent stack %q (outputName=%q, suffix=%q)", clusterName, fullParentReference, outputName, suffix)
		kubeConfig, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-cproc-kubeconfig", configBasedName, suffix), fullParentReference, outputName, true)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get kubeconfig from parent stack's resources")
		}
		if kubeConfig == "" {
			return nil, errors.Errorf("failed to get kubeconfig from parent stack's resources: empty")
		}
		kubeProviderName := fmt.Sprintf("%s-%s-computeproc-kubeconfig", input.ToResName(input.Descriptor.Name), clusterName)
		kubeProvider, err = sdkK8s.NewProvider(ctx, kubeProviderName, &sdkK8s.ProviderArgs{
			Kubeconfig:        kubernetes.SecretKubeconfig(kubeConfig),
			ClusterIdentifier: clusterIdentifierArg(kubeconfigClusterIdentifier(kubeConfig)),
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to provision kubeconfig provider for %q/%q in %q",
				stackName, input.Descriptor.Name, input.StackParams.Environment)
		}
	} else {
		return nil, errors.Errorf("unsupported users provision runtime %q for %q/%q in %q",
			pgCfg.UsersProvisionRuntime.Type, stackName, input.Descriptor.Name, input.StackParams.Environment)
	}

	gcpProvider, ok := params.Provider.(*gcp.Provider)
	if !ok {
		return nil, errors.Errorf("failed to convert provider to *gcp.Provider when processing compute context for %q", actualInstanceName)
	}
	appendContextParams := appendParams{
		config:          pgCfg,
		stack:           stack,
		collector:       collector,
		input:           input,
		rootPassword:    rootPassword,
		postgresName:    actualInstanceName, // Use actual instance name for database operations
		provisionParams: params,
		kubeProvider:    kubeProvider,
		gcpProvider:     gcpProvider,
		suffix:          suffix,
	}
	if params.ParentStack.UsesResource {
		if err := appendUsesPostgresResourceContext(ctx, appendContextParams); err != nil {
			return nil, errors.Wrapf(err, "failed to append consumes resource context")
		}
	} else if params.ParentStack.DependsOnResource != nil {
		appendContextParams.dependency = *params.ParentStack.DependsOnResource
		if err := appendDependsOnPostgresResourceContext(ctx, appendContextParams); err != nil {
			return nil, err
		}
	} else {
		return nil, errors.Errorf("postgres %q only supports `uses` or `dependency`, but it wasn't explicitly declared as being used", actualInstanceName)
	}

	return &api.ResourceOutput{
		Ref: nil,
	}, nil
}

// postgresConnectionNameEnv publishes project:region:instance to consumers
// that reach Cloud SQL without the sidecar (e.g. a Cloud Run backup service).
const postgresConnectionNameEnv = "POSTGRES_INSTANCE_CONNECTION_NAME"

type appendParams struct {
	stack           api.Stack
	collector       pApi.ComputeContextCollector
	input           api.ResourceInput
	provisionParams pApi.ProvisionParams
	dependency      api.StackConfigDependencyResource
	rootPassword    string
	postgresName    string
	gcpProvider     *gcp.Provider
	kubeProvider    *sdkK8s.Provider
	config          *gcpApi.PostgresGcpCloudsqlConfig
	suffix          any
}

func appendUsesPostgresResourceContext(ctx *sdk.Context, params appendParams) error {
	// set both dbname and username to stack name
	dbName := params.stack.Name
	userName := params.stack.Name

	database, err := sql.NewDatabase(ctx, dbName, &sql.DatabaseArgs{
		Project:  sdk.String(params.config.Project),
		Instance: sdk.String(params.postgresName),
		Name:     sdk.String(dbName),
	}, sdk.Provider(params.gcpProvider))
	if err != nil {
		return errors.Wrapf(err, "failed to create database %q for stack %q", dbName, params.stack.Name)
	}

	password, err := createUserForDatabase(ctx, userName, dbName, params)
	if err != nil {
		return errors.Wrapf(err, "failed to init user %q for database %q", userName, dbName)
	}

	addCloudsqlProxySidecarPreProcessor(ctx, params)

	params.collector.AddOutput(ctx, sdk.All(password.Result, database.Name).ApplyT(func(args []any) (any, error) {
		userPassword := args[0].(string)

		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("POSTGRES_USERNAME"), userName,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("POSTGRES_DATABASE"), dbName,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("POSTGRES_HOST"), cloudsqlProxyHost,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("POSTGRES_PORT"), "5432",
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddSecretEnvVariableIfNotExist(util.ToEnvVariableName("POSTGRES_PASSWORD"), userPassword,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)

		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("PGHOST"), cloudsqlProxyHost,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("PGPORT"), "5432",
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("PGDATABASE"), dbName,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("PGUSER"), userName,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddSecretEnvVariableIfNotExist(util.ToEnvVariableName("PGPASSWORD"), userPassword,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)

		tplExt := map[string]string{
			"password": userPassword,
			"user":     userName,
			"database": dbName,
			"host":     cloudsqlProxyHost,
			"port":     "5432",
		}
		if conn := params.config.InstanceConnectionName(params.postgresName); conn != "" {
			params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName(postgresConnectionNameEnv), conn,
				params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
			tplExt["connection-name"] = conn
		}
		params.collector.AddResourceTplExtension(params.input.Descriptor.Name, tplExt)

		return nil, nil
	}))

	return nil
}

func addCloudsqlProxySidecarPreProcessor(ctx *sdk.Context, params appendParams) {
	params.collector.AddPreProcessor(&kubernetes.SimpleContainerArgs{}, func(arg any) error {
		kubeArgs, ok := arg.(*kubernetes.SimpleContainerArgs)
		if !ok {
			return errors.Errorf("arg is not *kubernetes.Args")
		}
		// Live Namespace name from the just-created Namespace resource. Using this
		// Output (instead of recomputing via kubernetes.GenerateNamespaceName) keeps
		// the CSQL credential Secret in lock-step with the Namespace under both
		// fresh deploys (Output resolves to the isolated name) and migrated stacks
		// where #255's IgnoreChanges("metadata.name") keeps the Namespace's k8s
		// name parent-shared.
		cloudsqlProxy, err := createCloudsqlProxy(ctx, params, kubeArgs.NamespaceNameOutput)
		if err != nil {
			return errors.Wrapf(err, "failed to create cloudsql proxy for %q in stack %q", params.postgresName, params.stack.Name)
		}
		proxyContainer := cloudsqlProxy.ProxyContainer.ApplyT(func(arg any) corev1.ContainerArgs {
			return arg.(corev1.ContainerArgs)
		}).(corev1.ContainerOutput)
		if cloudsqlProxy.KubeServiceAccount != nil {
			return attachWorkloadIdentityProxy(kubeArgs, proxyContainer, cloudsqlProxy.KubeServiceAccount.Metadata.Name().Elem())
		}
		credsVolume := cloudsqlProxy.SqlProxySecret.Metadata.Name().ApplyT(func(arg any) corev1.VolumeArgs {
			return corev1.VolumeArgs{
				Name: sdk.String(lo.FromPtr(arg.(*string))),
				Secret: &corev1.SecretVolumeSourceArgs{
					SecretName: sdk.StringPtrFromPtr(arg.(*string)),
				},
			}
		}).(corev1.VolumeOutput)
		attachCloudsqlProxyAsNativeSidecar(kubeArgs, proxyContainer, credsVolume)
		return nil
	})
}

// attachCloudsqlProxyAsNativeSidecar wires the runtime proxy into kubeArgs as a native
// sidecar: its container goes in InitContainerOutputs (NOT SidecarOutputs) and its
// credential Secret volume rides along in VolumeOutputs. The init-container target is
// load-bearing — the container carries RestartPolicy: Always (set in cloudsqlProxyContainer),
// which the API server rejects on a regular container, and only the init-container placement
// gives the startup-probe ordering that stops the app from dialing localhost:5432 before the
// proxy is up. Kept as a tiny pure helper so that contract is unit-testable without the GCP
// provisioning path. The db-user-init Job puts the same container in its pod's
// InitContainers directly (init_pg_user_job.go).
func attachCloudsqlProxyAsNativeSidecar(kubeArgs *kubernetes.SimpleContainerArgs, proxyContainer corev1.ContainerOutput, credsVolume corev1.VolumeOutput) {
	kubeArgs.InitContainerOutputs = append(kubeArgs.InitContainerOutputs, proxyContainer)
	kubeArgs.VolumeOutputs = append(kubeArgs.VolumeOutputs, credsVolume)
}

// attachWorkloadIdentityProxy adds the keyless proxy as a native sidecar and
// runs the pod as the Workload Identity service account. A pod already bound to
// another service account cannot get the proxy's identity, so that is refused.
func attachWorkloadIdentityProxy(kubeArgs *kubernetes.SimpleContainerArgs, proxyContainer corev1.ContainerOutput, ksaName sdk.StringOutput) error {
	if kubeArgs.ServiceAccountName != nil {
		return errors.New("cloudsql proxy with proxyWorkloadIdentity needs the pod's serviceAccountName, which another resource already set")
	}
	kubeArgs.InitContainerOutputs = append(kubeArgs.InitContainerOutputs, proxyContainer)
	kubeArgs.ServiceAccountName = &ksaName
	return nil
}

func createCloudsqlProxy(ctx *sdk.Context, params appendParams, namespaceOutput sdk.StringInput) (*CloudSQLProxy, error) {
	// Fix for custom stacks: ensure input.StackParams.ParentEnv is set correctly for proper resource naming
	if params.provisionParams.ParentStack != nil && params.provisionParams.ParentStack.ParentEnv != "" &&
		params.provisionParams.ParentStack.ParentEnv != params.input.StackParams.Environment {
		// This is a custom stack - set ParentEnv so ToResName uses parent environment for resource naming
		params.input.StackParams.ParentEnv = params.provisionParams.ParentStack.ParentEnv
	}

	// Use environment-aware resource naming to avoid conflicts between custom stacks
	// This ensures service accounts are unique per environment (e.g., telegram-bot--on-sidecarcsql--production vs telegram-bot--on-sidecarcsql--staging)
	baseProxyName := fmt.Sprintf("%s-%s-sidecarcsql", params.stack.Name, params.postgresName)
	cloudsqlProxyName := kubernetes.SanitizeK8sName(params.input.ToResName(baseProxyName))
	cloudsqlProxy, err := NewCloudsqlProxy(ctx, CloudSQLProxyArgs{
		Name: cloudsqlProxyName,
		DBInstance: PostgresDBInstanceArgs{
			Project:      params.config.ProjectId,
			InstanceName: params.postgresName,
			Region:       lo.FromPtr(params.config.Region),
		},
		GcpProvider:      params.gcpProvider,
		KubeProvider:     params.kubeProvider,
		Metadata:         cloudsqlProxyMetaFromOutput(namespaceOutput, cloudsqlProxyName, params),
		PrivateIp:        params.config.UsesPrivateIpProxy(),
		WorkloadIdentity: params.config.UsesWorkloadIdentityProxy(),
	})
	if err != nil {
		return nil, err
	}
	params.collector.AddDependency(cloudsqlProxy.Account.ServiceAccount)
	for _, d := range cloudsqlProxy.Dependencies() {
		params.collector.AddDependency(d)
	}
	params.collector.AddOutput(ctx, cloudsqlProxy.ProxyContainer)
	return cloudsqlProxy, nil
}

// dependencyDatabaseName is the database a `dependencies:` consumer connects
// to: the owner stack's database in the CONSUMER's environment.
//
// The plugin runtime hands compute processors the parent's environment in
// StackParams.Environment, so that lookups of the parent's exports resolve.
// The database is not a parent export: an owner in env "tenant-a" under
// parentEnv "production" owns "<owner>--tenant-a". Naming it after the parent
// env points the consumer at "<owner>--production", another tenant's data.
// ParentInfo.StackEnv carries the consumer's own environment across the bus.
func dependencyDatabaseName(ownerStackName string, input api.ResourceInput, parent *pApi.ParentInfo) (string, error) {
	env := ""
	if input.StackParams != nil {
		env = input.StackParams.Environment
	}
	if parent != nil {
		switch {
		case parent.StackEnv != "":
			env = parent.StackEnv
		case parent.ParentEnv != "":
			// Environment is the parent's here; guessing would name the
			// parent env's database.
			return "", errors.Errorf("cannot name the database of %q: the consumer's environment (ParentInfo.StackEnv) is missing", ownerStackName)
		}
	}
	if env == "" {
		return "", errors.Errorf("cannot name the database of %q: no environment", ownerStackName)
	}
	return pApi.StackNameInEnv(ownerStackName, env), nil
}

func appendDependsOnPostgresResourceContext(ctx *sdk.Context, params appendParams) error {
	ownerStackName := pApi.CollapseStackReference(params.dependency.Owner)
	userName := fmt.Sprintf("%s--%s", params.stack.Name, params.dependency.Name)
	dbName, err := dependencyDatabaseName(ownerStackName, params.input, params.provisionParams.ParentStack)
	if err != nil {
		return err
	}

	password, err := createUserForDatabase(ctx, userName, dbName, params)
	if err != nil {
		return errors.Wrapf(err, "failed to init user %q for database %q", userName, dbName)
	}

	addCloudsqlProxySidecarPreProcessor(ctx, params)

	params.collector.AddOutput(ctx, sdk.All(password.Result).ApplyT(func(args []any) (any, error) {
		userPassword := args[0].(string)

		params.collector.AddSecretEnvVariableIfNotExist(util.ToEnvVariableName(fmt.Sprintf("POSTGRES_DEP_%s_PASSWORD", ownerStackName)), userPassword,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName(fmt.Sprintf("POSTGRES_DEP_%s_USERNAME", ownerStackName)), userName,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName(fmt.Sprintf("POSTGRES_DEP_%s_DATABASE", dbName)), dbName,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		// "localhost" is part of the published variable name; only the value is the address.
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName(fmt.Sprintf("POSTGRES_DEP_%s_HOST", "localhost")), cloudsqlProxyHost,
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)
		params.collector.AddEnvVariableIfNotExist(util.ToEnvVariableName(fmt.Sprintf("POSTGRES_DEP_%s_PORT", "5432")), "5432",
			params.input.Descriptor.Type, params.input.Descriptor.Name, params.provisionParams.ParentStack.StackName)

		params.collector.AddDependencyTplExtension(params.dependency.Name, params.input.Descriptor.Name, map[string]string{
			"password": userPassword,
			"user":     userName,
			"database": dbName,
			"host":     cloudsqlProxyHost,
			"port":     "5432",
		})

		return nil, nil
	}))

	return nil
}

func createUserForDatabase(ctx *sdk.Context, userName, dbName string, params appendParams) (*random.RandomPassword, error) {
	ctx.Export(fmt.Sprintf("%s-%s%s-username", userName, params.postgresName, params.suffix), sdk.String(userName))
	passwordName := fmt.Sprintf("%s-%s%s-password", userName, params.postgresName, params.suffix)
	password, err := random.NewRandomPassword(ctx, passwordName, &random.RandomPasswordArgs{
		Length:  sdk.Int(20),
		Special: sdk.Bool(false),
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to generate random password for postgres for user %q", userName)
	}
	ctx.Export(passwordName, password.Result)

	_, err = sql.NewUser(ctx, fmt.Sprintf("%s-%s-user", userName, params.postgresName), &sql.UserArgs{
		Password: password.Result,
		Project:  sdk.String(params.config.Project),
		Instance: sdk.String(params.postgresName),
		Name:     sdk.String(userName),
	}, sdk.Provider(params.gcpProvider))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create database user %q for database %q in stack %q", userName, dbName, params.stack.Name)
	}

	params.collector.AddPostProcessor(&kubernetes.SimpleContainer{}, func(c any) error {
		sc := c.(*kubernetes.SimpleContainer)
		dbInstanceArgs := PostgresDBInstanceArgs{
			Project:      params.config.ProjectId,
			InstanceName: params.postgresName,
			Region:       lo.FromPtr(params.config.Region),
		}
		// Sanitize names to comply with Kubernetes RFC 1123 requirements (no underscores)
		cloudsqlProxyName := kubernetes.SanitizeK8sName(util.TrimStringMiddle(fmt.Sprintf("%s-%s-initcsql", userName, params.postgresName), 60, "-"))
		// Init job + ad-hoc CloudSQL proxy must live in the same namespace as the consuming
		// pod so the proxy's credential Secret is mountable. Use the live Namespace.Metadata.Name()
		// Output from the just-deployed SimpleContainer (instead of recomputing via
		// GenerateNamespaceName), so we follow #255's IgnoreChanges("metadata.name") on the
		// Namespace: migrated stacks stay parent-shared, fresh stacks get the isolated name.
		namespaceOutput := sc.Namespace
		cloudsqlProxy, err := NewCloudsqlProxy(ctx, CloudSQLProxyArgs{
			Name:             cloudsqlProxyName,
			DBInstance:       dbInstanceArgs,
			GcpProvider:      params.gcpProvider,
			KubeProvider:     params.kubeProvider,
			Metadata:         cloudsqlProxyMetaFromOutput(namespaceOutput, cloudsqlProxyName, params),
			PrivateIp:        params.config.UsesPrivateIpProxy(),
			WorkloadIdentity: params.config.UsesWorkloadIdentityProxy(),
		}, sdk.DependsOn([]sdk.Resource{sc}))
		if err != nil {
			return errors.Wrapf(err, "failed to init cloudsql proxy")
		}

		_, err = NewInitDbUserJob(ctx, userName, InitDbUserJobArgs{
			Namespace: namespaceOutput,
			User: CloudsqlDbUser{
				Database: dbName,
				Username: userName,
			},
			RootPassword:   params.rootPassword,
			DBInstance:     dbInstanceArgs,
			CloudSQLProxy:  cloudsqlProxy,
			KubeProvider:   params.kubeProvider,
			DBInstanceType: PostgreSQL,
			InitImage:      lo.FromPtr(params.config.InitImage),
			Opts:           []sdk.ResourceOption{sdk.DependsOn(append(cloudsqlProxy.Dependencies(), sc))},
		})
		if err != nil {
			return errors.Wrapf(err, "failed to init user %q for database %q", userName, dbName)
		}
		return nil
	})

	return password, nil
}

func cloudsqlProxyMetaFromOutput(namespace sdk.StringInput, cloudsqlProxyName string, params appendParams) *v1.ObjectMetaArgs {
	return &v1.ObjectMetaArgs{
		Namespace: namespace,
		Name:      sdk.String(cloudsqlProxyName),
		Labels: sdk.StringMap{
			kubernetes.LabelAppType: sdk.String(kubernetes.AppTypeSimpleContainer),
			kubernetes.LabelScEnv:   sdk.String(params.input.StackParams.Environment),
			kubernetes.LabelAppName: sdk.String(params.input.StackParams.StackName),
		},
	}
}
