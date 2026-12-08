package provider

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

var _ resource.Resource = &ArtifactResource{}

func NewArtifactResource() resource.Resource {
	return &ArtifactResource{}
}

// ArtifactResource publishes one file from an APK package as an OCI artifact.
type ArtifactResource struct {
	popts ProviderOpts
}

// ArtifactResourceModel describes the resource data model.
type ArtifactResourceModel struct {
	Id         types.String `tfsdk:"id"`
	Ref        types.String `tfsdk:"ref"`
	FileDigest types.String `tfsdk:"file_digest"`

	Repo           types.String `tfsdk:"repo"`
	Repositories   types.List   `tfsdk:"repositories"`
	Keyring        types.List   `tfsdk:"keyring"`
	PackageName    types.String `tfsdk:"package_name"`
	PackageVersion types.String `tfsdk:"package_version"`
	PackageArch    types.String `tfsdk:"package_arch"`
	Path           types.String `tfsdk:"path"`
	ArtifactType   types.String `tfsdk:"artifact_type"`
	MediaType      types.String `tfsdk:"media_type"`
	Annotations    types.Map    `tfsdk:"annotations"`
}

func (r *ArtifactResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_artifact"
}

// Every input replaces the resource when it changes. The outputs are a
// digest of what the inputs name, so a change to any input is another
// artifact, and its ref cannot be known before it is pushed. An update in
// place would plan the old ref and then return a new one, which Terraform
// refuses after the push has happened.
func (r *ArtifactResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	str := func(description string, required bool) schema.StringAttribute {
		return schema.StringAttribute{
			MarkdownDescription: description,
			Required:            required,
			Optional:            !required,
			PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
		}
	}
	list := func(description string) schema.ListAttribute {
		return schema.ListAttribute{
			MarkdownDescription: description,
			Required:            true,
			ElementType:         basetypes.StringType{},
			PlanModifiers:       []planmodifier.List{listplanmodifier.RequiresReplace()},
		}
	}
	out := func(description string) schema.StringAttribute {
		return schema.StringAttribute{
			MarkdownDescription: description,
			Computed:            true,
			PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Publish one file from an APK package as an OCI artifact. " +
			"The manifest has the given artifact type, an empty config, and one layer holding the file's bytes as they are in the package, as `oras push --artifact-type` writes for one file. " +
			"The package is checked against its signed index before anything is pushed, and the same package and inputs give the same digest. " +
			"Nothing is tagged or signed here: pass `ref` to `oci_tag` and to a signing resource.",
		Attributes: map[string]schema.Attribute{
			"repo":            str("The OCI repository the artifact is pushed to.", true),
			"repositories":    list("The APK repositories the package is looked up in."),
			"keyring":         list("The keys the repositories' indexes are checked with."),
			"package_name":    str("The package that holds the file.", true),
			"package_version": str("The package version. A bare version such as `1.2.3-r0` is matched exactly. A version that starts with an APK operator is used as that constraint, so `~1.2.3` takes the newest release of 1.2.3. The newest version is used when it is not set, and then only when the resource is created: a later apply does not look for a newer package. Pin the version, and change it to publish another build.", false),
			"package_arch":    str("The architecture of the package to fetch. Defaults to the host's.", false),
			"path":            str("The file inside the package, such as `usr/share/java/app.jar`. It must be a regular file.", true),
			"artifact_type":   str("The manifest's `artifactType`.", true),
			"media_type":      str("The media type of the layer that holds the file.", true),
			"annotations": schema.MapAttribute{
				MarkdownDescription: "Annotations on the manifest.",
				Optional:            true,
				ElementType:         basetypes.StringType{},
				PlanModifiers:       []planmodifier.Map{mapplanmodifier.RequiresReplace()},
			},

			"ref":         out("The pushed artifact, as `{repo}@sha256:deadbeef`."),
			"file_digest": out("The sha256 digest of the file, which is also the layer's digest."),
			"id":          out("The pushed artifact, as `{repo}@sha256:deadbeef`."),
		},
	}
}

func (r *ArtifactResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Prevent panic if the provider has not been configured.
	if req.ProviderData == nil {
		return
	}
	popts, ok := req.ProviderData.(*ProviderOpts)
	if !ok || popts == nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("invalid provider data: %v", req.ProviderData))
		return
	}
	r.popts = *popts
}

func (r *ArtifactResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data ArtifactResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	src := apkSource{arch: data.PackageArch.ValueString()}
	annotations := map[string]string{}
	resp.Diagnostics.Append(data.Repositories.ElementsAs(ctx, &src.repositories, false)...)
	resp.Diagnostics.Append(data.Keyring.ElementsAs(ctx, &src.keyring, false)...)
	if !data.Annotations.IsNull() {
		resp.Diagnostics.Append(data.Annotations.ElementsAs(ctx, &annotations, false)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	want := strings.TrimPrefix(path.Clean(data.Path.ValueString()), "/")
	_, file, err := fetchPackageFile(ctx, src, data.PackageName.ValueString(), data.PackageVersion.ValueString(),
		func(p string) bool { return p == want })
	if err != nil {
		resp.Diagnostics.AddError("Reading the package", err.Error())
		return
	}
	art, err := newArtifact(file, path.Base(want), data.ArtifactType.ValueString(), data.MediaType.ValueString(), annotations)
	if err != nil {
		resp.Diagnostics.AddError("Building the artifact", err.Error())
		return
	}
	ref, err := art.push(data.Repo.ValueString(), r.popts.withContext(ctx))
	if err != nil {
		resp.Diagnostics.AddError("Pushing the artifact", err.Error())
		return
	}

	data.Ref = types.StringValue(ref.String())
	data.Id = types.StringValue(ref.String())
	data.FileDigest = types.StringValue(art.fileDigest.String())
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// Read keeps the state as it is: the artifact is addressed by digest, so a
// reference that was pushed cannot come to mean other content.
func (r *ArtifactResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
}

// Update is never reached: every input replaces the resource.
func (r *ArtifactResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError("Update is not supported", "every input of oci_artifact replaces the resource")
}

// Delete only forgets the artifact. Registries rarely allow deletion, and a
// published digest may be in use.
func (r *ArtifactResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
}
