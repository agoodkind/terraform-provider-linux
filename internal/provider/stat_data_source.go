package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-linux/internal/system"
)

var _ datasource.DataSourceWithConfigure = (*statDataSource)(nil)

// newStatDataSource returns the linux_stat data source.
func newStatDataSource() *statDataSource {
	return &statDataSource{}
}

type statDataSource struct {
	dataSourceBase
}

type statDataModel struct {
	ID         types.String `tfsdk:"id"`
	Path       types.String `tfsdk:"path"`
	Follow     types.Bool   `tfsdk:"follow"`
	Exists     types.Bool   `tfsdk:"exists"`
	Type       types.String `tfsdk:"type"`
	Mode       types.String `tfsdk:"mode"`
	Owner      types.String `tfsdk:"owner"`
	Group      types.String `tfsdk:"group"`
	UID        types.Int64  `tfsdk:"uid"`
	GID        types.Int64  `tfsdk:"gid"`
	Size       types.Int64  `tfsdk:"size"`
	LinkTarget types.String `tfsdk:"link_target"`
}

func (d *statDataSource) Metadata(
	_ context.Context,
	req datasource.MetadataRequest,
	resp *datasource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_stat"
}

func (d *statDataSource) Schema(
	_ context.Context,
	_ datasource.SchemaRequest,
	resp *datasource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Tells whether a path exists and what it is, like Ansible's " +
			"`stat`: use it to test that a file or " +
			"a directory exists. " +
			"A missing path is not an error: `exists` is `false` and the other attributes are null.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "The path."},
			attrPath: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Absolute path.",
				Validators:          []validator.String{pathValidator{}},
			},
			"follow": schema.BoolAttribute{
				Optional:            true,
				MarkdownDescription: "Describe the target of a symbolic link rather than the link. Defaults to `false`.",
			},
			attrExists: schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether something exists at the path.",
			},
			attrType: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`file`, `directory`, `symlink` or `other`.",
			},
			attrMode: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Permissions, as four octal digits.",
			},
			attrOwner: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Owner name, or UID when it has none.",
			},
			attrGroup: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Group name, or GID when it has none.",
			},
			attrUID: schema.Int64Attribute{Computed: true, MarkdownDescription: "Owner ID."},
			attrGID: schema.Int64Attribute{Computed: true, MarkdownDescription: "Group ID."},
			attrSize: schema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "Size in bytes.",
			},
			"link_target": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Target of a symbolic link.",
			},
		},
	}
}

func (d *statDataSource) Read(
	ctx context.Context,
	req datasource.ReadRequest,
	resp *datasource.ReadResponse,
) {
	var model statDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	filePath := model.Path.ValueString()
	model.ID = model.Path
	model.Type = types.StringNull()
	model.Mode = types.StringNull()
	model.Owner = types.StringNull()
	model.Group = types.StringNull()
	model.LinkTarget = types.StringNull()
	model.UID = types.Int64Null()
	model.GID = types.Int64Null()
	model.Size = types.Int64Null()

	stat := d.client.Stat
	if model.Follow.ValueBool() {
		stat = d.client.StatFollow
	}

	info, err := stat(ctx, filePath)
	switch {
	case system.IsNotExist(err):
		model.Exists = types.BoolValue(false)
		resp.Diagnostics.Append(resp.State.Set(ctx, model)...)

		return
	case err != nil:
		resp.Diagnostics.AddError("Cannot stat path", err.Error())

		return
	}

	model.Exists = types.BoolValue(true)
	model.Type = types.StringValue(string(info.Type))
	model.Mode = types.StringValue(info.Mode)
	model.Owner = types.StringValue(info.Owner)
	model.Group = types.StringValue(info.Group)
	model.UID = int64Value(info.UID)
	model.GID = int64Value(info.GID)
	model.Size = types.Int64Value(info.Size)
	if info.Type == system.TypeSymlink {
		target, err := d.client.Readlink(ctx, filePath)
		if err != nil {
			resp.Diagnostics.AddError("Cannot read link", err.Error())

			return
		}

		model.LinkTarget = types.StringValue(target)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}
