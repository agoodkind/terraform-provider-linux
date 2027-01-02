package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-linux/internal/system"
)

var (
	_ resource.ResourceWithConfigure   = (*groupResource)(nil)
	_ resource.ResourceWithImportState = (*groupResource)(nil)
)

// newGroupResource returns the linux_group resource.
func newGroupResource() *groupResource {
	return &groupResource{}
}

type groupResource struct {
	resourceBase
}

type groupModel struct {
	ID     types.String `tfsdk:"id"`
	Name   types.String `tfsdk:"name"`
	GID    types.Int64  `tfsdk:"gid"`
	System types.Bool   `tfsdk:"system"`
}

func (r *groupResource) Metadata(
	_ context.Context,
	req resource.MetadataRequest,
	resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_group"
}

func (r *groupResource) Schema(
	_ context.Context,
	_ resource.SchemaRequest,
	resp *resource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a group with `groupadd`, `groupmod` and `groupdel`. An existing group is adopted. " +
			"Destroying the resource deletes the group only if this resource created it. Add users to it " +
			"with `linux_user.groups`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descGroupName,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			attrName: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: descGroupName,
				Validators:          []validator.String{accountNameValidator},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			attrGID: schema.Int64Attribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Group ID. Defaults to the next free one.",
				Validators:          []validator.Int64{int64validator.AtLeast(0)},
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"system": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				MarkdownDescription: "Create a system group. Only used on creation. Defaults to `false`.",
				PlanModifiers:       []planmodifier.Bool{boolplanmodifier.RequiresReplace()},
			},
		},
	}
}

func (r *groupResource) Create(
	ctx context.Context,
	req resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	var plan groupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	name, gid := plan.Name.ValueString(), knownInt64(plan.GID)
	group, err := r.client.Group(ctx, name)
	switch {
	case system.IsNotExist(err):
		err = r.client.CreateGroup(ctx, name, gid, plan.System.ValueBool())
		if err == nil {
			markCreated(ctx, resp.Private, &resp.Diagnostics)
		}
	case err == nil && gid != "" && gid != group.GID:
		err = r.client.SetGroupID(ctx, name, gid)
	}

	if err != nil {
		resp.Diagnostics.AddError("Cannot create group", err.Error())

		return
	}

	plan.ID = plan.Name
	r.refresh(ctx, &plan, resp.Diagnostics.AddError)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *groupResource) Read(
	ctx context.Context,
	req resource.ReadRequest,
	resp *resource.ReadResponse,
) {
	var state groupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	group, err := r.client.Group(ctx, state.Name.ValueString())
	if system.IsNotExist(err) {
		resp.State.RemoveResource(ctx)

		return
	}

	if err != nil {
		resp.Diagnostics.AddError("Cannot read group", err.Error())

		return
	}

	state.ID = state.Name
	state.GID = int64Value(group.GID)
	if state.System.IsNull() {
		state.System = types.BoolValue(false)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *groupResource) Update(
	ctx context.Context,
	req resource.UpdateRequest,
	resp *resource.UpdateResponse,
) {
	var plan, state groupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if gid := knownInt64(plan.GID); gid != "" && !plan.GID.Equal(state.GID) {
		if err := r.client.SetGroupID(ctx, plan.Name.ValueString(), gid); err != nil {
			resp.Diagnostics.AddError("Cannot update group", err.Error())

			return
		}
	}

	r.refresh(ctx, &plan, resp.Diagnostics.AddError)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *groupResource) Delete(
	ctx context.Context,
	req resource.DeleteRequest,
	resp *resource.DeleteResponse,
) {
	var state groupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !wasCreated(ctx, req.Private, &resp.Diagnostics) {
		return
	}

	name := state.Name.ValueString()
	if _, err := r.client.Group(ctx, name); system.IsNotExist(err) {
		return
	}

	if err := r.client.DeleteGroup(ctx, name); err != nil {
		resp.Diagnostics.AddError("Cannot delete group", err.Error())
	}
}

func (r *groupResource) ImportState(
	ctx context.Context,
	req resource.ImportStateRequest,
	resp *resource.ImportStateResponse,
) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attrName), req.ID)...)
}

func (r *groupResource) refresh(
	ctx context.Context,
	model *groupModel,
	addError func(string, string),
) {
	group, err := r.client.Group(ctx, model.Name.ValueString())
	if err != nil {
		addError("Cannot read group", err.Error())

		return
	}

	model.GID = int64Value(group.GID)
}

var _ datasource.DataSourceWithConfigure = (*groupDataSource)(nil)

// newGroupDataSource returns the linux_group data source.
func newGroupDataSource() *groupDataSource {
	return &groupDataSource{}
}

type groupDataSource struct {
	dataSourceBase
}

type groupDataModel struct {
	ID      types.String `tfsdk:"id"`
	Name    types.String `tfsdk:"name"`
	Exists  types.Bool   `tfsdk:"exists"`
	GID     types.Int64  `tfsdk:"gid"`
	Members types.List   `tfsdk:"members"`
}

func (d *groupDataSource) Metadata(
	_ context.Context,
	req datasource.MetadataRequest,
	resp *datasource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_group"
}

func (d *groupDataSource) Schema(
	_ context.Context,
	_ datasource.SchemaRequest,
	resp *datasource.SchemaResponse,
) {
	resp.Schema = dsschema.Schema{
		MarkdownDescription: "Reads a group, like `getent group`. A missing group is not " +
			"an error: `exists` is `false` and the " +
			"other attributes are null.",
		Attributes: map[string]dsschema.Attribute{
			"id": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descGroupName,
			},
			attrName: dsschema.StringAttribute{
				Required:            true,
				MarkdownDescription: descGroupName,
				Validators:          []validator.String{accountNameValidator},
			},
			attrExists: dsschema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether the group exists.",
			},
			attrGID: dsschema.Int64Attribute{Computed: true, MarkdownDescription: "Group ID."},
			"members": dsschema.ListAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "Users having the group as a supplementary group.",
			},
		},
	}
}

func (d *groupDataSource) Read(
	ctx context.Context,
	req datasource.ReadRequest,
	resp *datasource.ReadResponse,
) {
	var model groupDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	group, err := d.client.Group(ctx, model.Name.ValueString())
	if err != nil && !system.IsNotExist(err) {
		resp.Diagnostics.AddError("Cannot read group", err.Error())

		return
	}

	model.ID = model.Name
	model.Exists = types.BoolValue(err == nil)
	model.GID, model.Members = types.Int64Null(), types.ListNull(types.StringType)
	if err == nil {
		model.GID = int64Value(group.GID)
		members, diags := types.ListValueFrom(ctx, types.StringType, group.Members)
		resp.Diagnostics.Append(diags...)
		model.Members = members
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}
