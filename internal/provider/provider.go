package provider

import (
	"context"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/function"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

var _ provider.ProviderWithFunctions = &OCIProvider{}

// OCIProvider defines the provider implementation.
type OCIProvider struct {
	// version is set to the provider version on release, "dev" when the
	// provider is built and ran locally, and "test" when running acceptance
	// testing.
	version string

	defaultExecTimeoutSeconds int64
	skipExecTests             bool
}

// OCIProviderModel describes the provider data model.
type OCIProviderModel struct {
	DefaultExecTimeoutSeconds *int64 `tfsdk:"default_exec_timeout_seconds"`
	SkipExecTests             *bool  `tfsdk:"skip_exec_tests"`

	ExtraRepositories types.List   `tfsdk:"extra_repositories"`
	ExtraKeyring      types.List   `tfsdk:"extra_keyring"`
	DefaultArch       types.String `tfsdk:"default_arch"`
}

type ProviderOpts struct {
	ropts                     []remote.Option
	defaultExecTimeoutSeconds int64
	skipExecTests             bool

	// apk is where oci_artifact looks its packages up.
	apk apkSource
}

func (p *ProviderOpts) withContext(ctx context.Context) []remote.Option {
	return append([]remote.Option{remote.WithContext(ctx)}, p.ropts...)
}

func (p *OCIProvider) Metadata(ctx context.Context, req provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "oci"
	resp.Version = p.version
}

func (p *OCIProvider) Schema(ctx context.Context, req provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"default_exec_timeout_seconds": schema.Int64Attribute{
				MarkdownDescription: "Default timeout for exec tests",
				Optional:            true,
			},
			"skip_exec_tests": schema.BoolAttribute{
				MarkdownDescription: "If true, skip oci_exec_test tests",
				Optional:            true,
			},
			"extra_repositories": schema.ListAttribute{
				MarkdownDescription: "The APK repositories `oci_artifact` looks packages up in.",
				Optional:            true,
				ElementType:         basetypes.StringType{},
			},
			"extra_keyring": schema.ListAttribute{
				MarkdownDescription: "The keys the indexes of those repositories are checked with.",
				Optional:            true,
				ElementType:         basetypes.StringType{},
			},
			"default_arch": schema.StringAttribute{
				MarkdownDescription: "The architecture `oci_artifact` fetches packages for when a resource names none. Defaults to the host's.",
				Optional:            true,
			},
		},
	}
}

func (p *OCIProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var data OCIProviderModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	kc := authn.NewMultiKeychain(google.Keychain, authn.RefreshingKeychain(authn.DefaultKeychain, 30*time.Minute))
	ropts := []remote.Option{remote.WithAuthFromKeychain(kc), remote.WithUserAgent("terraform-provider-oci")}

	// These errors are impossible in current impl, but we can't return an err, so panic.
	puller, err := remote.NewPuller(ropts...)
	if err != nil {
		resp.Diagnostics.AddError("NewPuller", err.Error())
		return
	}

	pusher, err := remote.NewPusher(ropts...)
	if err != nil {
		resp.Diagnostics.AddError("NewPusher", err.Error())
		return
	}

	ropts = append(ropts, remote.Reuse(puller), remote.Reuse(pusher))

	opts := &ProviderOpts{
		ropts: ropts,
	}
	// A value that is not known until apply is left empty for the plan.
	// ElementsAs and ValueString skip null and unknown values alike.
	resp.Diagnostics.Append(data.ExtraRepositories.ElementsAs(ctx, &opts.apk.repositories, true)...)
	resp.Diagnostics.Append(data.ExtraKeyring.ElementsAs(ctx, &opts.apk.keyring, true)...)
	if resp.Diagnostics.HasError() {
		return
	}
	opts.apk.arch = data.DefaultArch.ValueString()
	if p.defaultExecTimeoutSeconds != 0 {
		// This is only for testing, so we can inject provider config
		opts.defaultExecTimeoutSeconds = p.defaultExecTimeoutSeconds
	} else if data.DefaultExecTimeoutSeconds != nil {
		opts.defaultExecTimeoutSeconds = *data.DefaultExecTimeoutSeconds
	}

	opts.skipExecTests = p.skipExecTests || (data.SkipExecTests != nil && *data.SkipExecTests)

	resp.DataSourceData = opts
	resp.ResourceData = opts
}

func (p *OCIProvider) Resources(ctx context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewAppendResource,
		NewArtifactResource,
		NewTagResource,
		NewTagsResource,
	}
}

func (p *OCIProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewStructureTestDataSource,
		NewExecTestDataSource,
		NewRefDataSource,
	}
}

func (p *OCIProvider) Functions(ctx context.Context) []func() function.Function {
	return []func() function.Function{
		NewParseFunction,
		NewGetFunction,
	}
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &OCIProvider{
			version: version,
		}
	}
}
