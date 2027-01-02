package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-linux/internal/system"
)

const (
	contentWOAttribute        = "content_wo"
	contentWOVersionAttribute = "content_wo_version"
	appliedSHA256StateKey     = "applied_sha256"
)

var (
	_ resource.ResourceWithConfigure        = (*fileResource)(nil)
	_ resource.ResourceWithConfigValidators = (*fileResource)(nil)
	_ resource.ResourceWithImportState      = (*fileResource)(nil)
	_ resource.ResourceWithModifyPlan       = (*fileResource)(nil)
)

// newFileResource returns the linux_file resource.
func newFileResource() *fileResource {
	return &fileResource{}
}

type fileResource struct {
	resourceBase
}

type fileModel struct {
	ID               types.String `tfsdk:"id"`
	Path             types.String `tfsdk:"path"`
	Content          types.String `tfsdk:"content"`
	ContentBase64    types.String `tfsdk:"content_base64"`
	ContentWO        types.String `tfsdk:"content_wo"`
	ContentWOVersion types.Int64  `tfsdk:"content_wo_version"`
	Mode             types.String `tfsdk:"mode"`
	Owner            types.String `tfsdk:"owner"`
	Group            types.String `tfsdk:"group"`
	CreateParents    types.Bool   `tfsdk:"create_parents"`
	SHA256           types.String `tfsdk:"sha256"`
}

// data returns the configured content, and whether it is known.
func (m *fileModel) data() ([]byte, bool, error) {
	if !m.ContentBase64.IsNull() {
		if m.ContentBase64.IsUnknown() {
			return nil, false, nil
		}

		data, err := base64.StdEncoding.DecodeString(m.ContentBase64.ValueString())
		if err != nil {
			slog.Warn("failed to decode base64 file content", "err", err)

			return nil, true, fmt.Errorf("decoding base64 content: %w", err)
		}

		return data, true, nil
	}

	if m.Content.IsUnknown() {
		return nil, false, nil
	}

	return []byte(m.Content.ValueString()), true, nil
}

func (m *fileModel) attributes() system.Attributes {
	return system.Attributes{
		Mode:  knownString(m.Mode),
		Owner: knownString(m.Owner),
		Group: knownString(m.Group),
	}
}

func (r *fileResource) Metadata(
	_ context.Context,
	req resource.MetadataRequest,
	resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_file"
}

func (r *fileResource) Schema(
	_ context.Context,
	_ resource.SchemaRequest,
	resp *resource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a file: its content, permissions and ownership. The " +
			"file is replaced atomically, so " +
			"readers never see it half written.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descFilePath,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			attrPath: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: descAbsoluteFilePath,
				Validators:          []validator.String{pathValidator{}},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			attrContent: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Content of the file, as UTF-8 text. " +
					"Conflicts with `content_base64` and `content_wo`.",
			},
			"content_base64": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Content of the file, base64-encoded, for binary files. " +
					"Conflicts with `content` and `content_wo`.",
				Validators: []validator.String{base64Validator{}},
			},
			contentWOAttribute: schema.StringAttribute{
				Optional:  true,
				Sensitive: true,
				WriteOnly: true,
				MarkdownDescription: "Write-only UTF-8 content of the file, omitted from plans and state. " +
					"Conflicts with `content` and `content_base64`. Requires `content_wo_version`.",
				Validators: []validator.String{
					stringvalidator.AlsoRequires(path.MatchRoot(contentWOVersionAttribute)),
				},
			},
			contentWOVersionAttribute: schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "Version counter for `content_wo`. " +
					"Increment this value to write updated `content_wo` to the host. Requires `content_wo`.",
				Validators: []validator.Int64{
					int64validator.AtLeast(1),
					int64validator.AlsoRequires(path.MatchRoot(contentWOAttribute)),
				},
			},
			attrMode: schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("0644"),
				MarkdownDescription: "Permissions, in octal. Defaults to `0644`.",
				Validators:          []validator.String{modeValidator},
			},
			attrOwner: schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: descOwner,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			attrGroup: schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: descGroup,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			attrCreateParents: schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
				MarkdownDescription: "Create missing parent directories. They are not removed with the file. Defaults to `true`.",
			},
			attrSHA256: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "SHA-256 digest of the content, hex-encoded. " +
					"Known at plan time for `content` and `content_base64`; " +
					"computed at apply time when writing `content_wo`.",
			},
		},
	}
}

func (r *fileResource) ConfigValidators(context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.ExactlyOneOf(
			path.MatchRoot("content"),
			path.MatchRoot("content_base64"),
			path.MatchRoot(contentWOAttribute),
		),
	}
}

func (r *fileResource) ModifyPlan(
	ctx context.Context,
	req resource.ModifyPlanRequest,
	resp *resource.ModifyPlanResponse,
) {
	if req.Plan.Raw.IsNull() {
		return
	}

	var plan fileModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	sum, ok := plannedSHA256(ctx, req, plan, &resp.Diagnostics)
	if !ok || resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(attrSHA256), sum)...)
}

func plannedSHA256(
	ctx context.Context,
	req resource.ModifyPlanRequest,
	plan fileModel,
	diags *diag.Diagnostics,
) (types.String, bool) {
	if plan.ContentWOVersion.IsNull() {
		data, known, err := plan.data()
		if err != nil {
			return types.StringNull(), false // Reported by the validator.
		}

		if known {
			return types.StringValue(sha256Hex(data)), true
		}

		return types.StringUnknown(), true
	}

	if req.State.Raw.IsNull() {
		return types.StringUnknown(), true
	}

	var state fileModel
	diags.Append(req.State.Get(ctx, &state)...)
	if diags.HasError() {
		return types.StringNull(), false
	}

	appliedHash, privDiags := req.Private.GetKey(ctx, appliedSHA256StateKey)
	diags.Append(privDiags...)
	if diags.HasError() {
		return types.StringNull(), false
	}

	sameSource := state.Content.IsNull() &&
		state.ContentBase64.IsNull() &&
		state.ContentWOVersion.Equal(plan.ContentWOVersion)
	matchesApplied := decodeAppliedSHA256(appliedHash) == state.SHA256.ValueString()
	if sameSource && matchesApplied {
		return state.SHA256, true
	}

	return types.StringUnknown(), true
}

func (r *fileResource) Create(
	ctx context.Context,
	req resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	var plan fileModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	data, diags := resolveFileContent(ctx, plan, req.Config)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	filePath := plan.Path.ValueString()
	if err := r.client.WriteFile(
		ctx,
		filePath,
		bytes.NewReader(data),
		plan.attributes(),
		plan.CreateParents.ValueBool(),
	); err != nil {
		resp.Diagnostics.AddError("Cannot create file", err.Error())

		return
	}

	sum := sha256Hex(data)
	plan.ID = plan.Path
	plan.SHA256 = types.StringValue(sum)
	plan.ContentWO = types.StringNull()
	r.refreshAttributes(ctx, &plan, resp.Diagnostics.AddError)
	setAppliedSHA256(ctx, resp.Private, sum, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *fileResource) Read(
	ctx context.Context,
	req resource.ReadRequest,
	resp *resource.ReadResponse,
) {
	var state fileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	filePath := state.Path.ValueString()

	info, err := r.client.Stat(ctx, filePath)
	if system.IsNotExist(err) {
		resp.State.RemoveResource(ctx)

		return
	}

	if err != nil {
		resp.Diagnostics.AddError("Cannot read file", err.Error())

		return
	}

	if info.Type != system.TypeFile {
		// Recreating the resource replaces whatever is there with a file.
		resp.Diagnostics.AddWarning(
			"Not a regular file",
			fmt.Sprintf("%s is a %s, it will be replaced by a file.", filePath, info.Type),
		)
		resp.State.RemoveResource(ctx)

		return
	}

	// Only download the content when it changed.
	sum, err := r.client.FileSHA256(ctx, filePath)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read file", err.Error())

		return
	}

	if !state.ContentWOVersion.IsNull() {
		state.Content = types.StringNull()
		state.ContentBase64 = types.StringNull()
		state.ContentWO = types.StringNull()
		state.SHA256 = types.StringValue(sum)
	} else if sum != state.SHA256.ValueString() {
		data, err := r.client.ReadFile(ctx, filePath)
		if err != nil {
			resp.Diagnostics.AddError("Cannot read file", err.Error())

			return
		}

		if !state.ContentBase64.IsNull() || (state.Content.IsNull() && !utf8.Valid(data)) {
			state.ContentBase64 = types.StringValue(base64.StdEncoding.EncodeToString(data))
		} else {
			state.Content = types.StringValue(string(data))
		}

		state.SHA256 = types.StringValue(sha256Hex(data))
	}

	state.ID = state.Path
	state.Mode = modeValue(state.Mode, info.Mode)
	state.Owner = ownerValue(state.Owner, info.Owner, info.UID)
	state.Group = ownerValue(state.Group, info.Group, info.GID)
	if state.CreateParents.IsNull() {
		state.CreateParents = types.BoolValue(true)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *fileResource) Update(
	ctx context.Context,
	req resource.UpdateRequest,
	resp *resource.UpdateResponse,
) {
	var plan, state fileModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	filePath := plan.Path.ValueString()
	sum := state.SHA256.ValueString()
	contentIsCurrent := !plan.SHA256.IsUnknown() && plan.SHA256.Equal(state.SHA256)

	var err error
	if !contentIsCurrent {
		data, diags := resolveFileContent(ctx, plan, req.Config)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}

		sum = sha256Hex(data)
		if sum != state.SHA256.ValueString() {
			err = r.client.WriteFile(
				ctx,
				filePath,
				bytes.NewReader(data),
				plan.attributes(),
				plan.CreateParents.ValueBool(),
			)
		} else if plan.attributes() != state.attributes() {
			err = r.client.SetAttributes(ctx, filePath, plan.attributes())
		}
	} else if plan.attributes() != state.attributes() {
		err = r.client.SetAttributes(ctx, filePath, plan.attributes())
	}

	if err != nil {
		resp.Diagnostics.AddError("Cannot update file", err.Error())

		return
	}

	plan.SHA256 = types.StringValue(sum)
	plan.ContentWO = types.StringNull()
	r.refreshAttributes(ctx, &plan, resp.Diagnostics.AddError)
	setAppliedSHA256(ctx, resp.Private, sum, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *fileResource) Delete(
	ctx context.Context,
	req resource.DeleteRequest,
	resp *resource.DeleteResponse,
) {
	var state fileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.client.Remove(ctx, state.Path.ValueString()); err != nil {
		resp.Diagnostics.AddError("Cannot delete file", err.Error())
	}
}

func (r *fileResource) ImportState(
	ctx context.Context,
	req resource.ImportStateRequest,
	resp *resource.ImportStateResponse,
) {
	if err := system.CheckPath(req.ID); err != nil {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			fmt.Sprintf("The ID must be the path of the file: %q %s.", req.ID, err),
		)

		return
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attrPath), req.ID)...)
}

// refreshAttributes stores the actual mode, owner and group of the file.
func (r *fileResource) refreshAttributes(
	ctx context.Context,
	model *fileModel,
	addError func(string, string),
) {
	info, err := r.client.Stat(ctx, model.Path.ValueString())
	if err != nil {
		addError("Cannot read file", err.Error())

		return
	}

	model.Mode = modeValue(model.Mode, info.Mode)
	model.Owner = ownerValue(model.Owner, info.Owner, info.UID)
	model.Group = ownerValue(model.Group, info.Group, info.GID)
}

func resolveFileContent(
	ctx context.Context,
	plan fileModel,
	config tfsdk.Config,
) ([]byte, diag.Diagnostics) {
	if plan.ContentWOVersion.IsNull() {
		data, _, err := plan.data()
		if err != nil {
			var diags diag.Diagnostics
			diags.AddAttributeError(
				path.Root("content_base64"),
				"Invalid base64 content",
				err.Error(),
			)

			return nil, diags
		}

		return data, nil
	}

	var writeOnlyContent types.String
	diags := config.GetAttribute(ctx, path.Root(contentWOAttribute), &writeOnlyContent)
	if diags.HasError() {
		return nil, diags
	}

	if writeOnlyContent.IsNull() || writeOnlyContent.IsUnknown() {
		diags.AddAttributeError(
			path.Root(contentWOAttribute),
			"Missing write-only content",
			"A known value for content_wo is required when content_wo_version is set.",
		)

		return nil, diags
	}

	return []byte(writeOnlyContent.ValueString()), diags
}

type appliedSHA256Document struct {
	SHA256 string `json:"sha256"`
}

func setAppliedSHA256(
	ctx context.Context,
	private privateSetter,
	hash string,
	diags *diag.Diagnostics,
) {
	document, err := json.Marshal(appliedSHA256Document{SHA256: hash})
	if err != nil {
		diags.AddError("Cannot store applied hash", err.Error())

		return
	}

	diags.Append(private.SetKey(ctx, appliedSHA256StateKey, document)...)
}

func decodeAppliedSHA256(document []byte) string {
	var decoded appliedSHA256Document
	if err := json.Unmarshal(document, &decoded); err != nil {
		return ""
	}

	return decoded.SHA256
}

var _ datasource.DataSourceWithConfigure = (*fileDataSource)(nil)

// newFileDataSource returns the linux_file data source.
func newFileDataSource() *fileDataSource {
	return &fileDataSource{}
}

type fileDataSource struct {
	dataSourceBase
}

type fileDataModel struct {
	ID            types.String `tfsdk:"id"`
	Path          types.String `tfsdk:"path"`
	Content       types.String `tfsdk:"content"`
	ContentBase64 types.String `tfsdk:"content_base64"`
	SHA256        types.String `tfsdk:"sha256"`
	Mode          types.String `tfsdk:"mode"`
	Owner         types.String `tfsdk:"owner"`
	Group         types.String `tfsdk:"group"`
}

func (d *fileDataSource) Metadata(
	_ context.Context,
	req datasource.MetadataRequest,
	resp *datasource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_file"
}

func (d *fileDataSource) Schema(
	_ context.Context,
	_ datasource.SchemaRequest,
	resp *datasource.SchemaResponse,
) {
	resp.Schema = dsschema.Schema{
		MarkdownDescription: "Reads a file.",
		Attributes: map[string]dsschema.Attribute{
			"id": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descFilePath,
			},
			attrPath: dsschema.StringAttribute{
				Required:            true,
				MarkdownDescription: descAbsoluteFilePath,
				Validators:          []validator.String{pathValidator{}},
			},
			attrContent: dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Content of the file, as text.",
			},
			"content_base64": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Content of the file, base64-encoded.",
			},
			attrSHA256: dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "SHA-256 digest of the content, hex-encoded.",
			},
			attrMode: dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Permissions, as four octal digits.",
			},
			attrOwner: dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Owner name, or UID when it has none.",
			},
			attrGroup: dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Group name, or GID when it has none.",
			},
		},
	}
}

func (d *fileDataSource) Read(
	ctx context.Context,
	req datasource.ReadRequest,
	resp *datasource.ReadResponse,
) {
	var model fileDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	filePath := model.Path.ValueString()
	info, err := d.client.Stat(ctx, filePath)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read file", err.Error())

		return
	}

	if info.Type == system.TypeDirectory {
		resp.Diagnostics.AddError("Cannot read file", filePath+" is a directory.")

		return
	}

	data, err := d.client.ReadFile(ctx, filePath)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read file", err.Error())

		return
	}

	model.ID = model.Path
	model.Content = types.StringValue(string(data))
	model.ContentBase64 = types.StringValue(base64.StdEncoding.EncodeToString(data))
	model.SHA256 = types.StringValue(sha256Hex(data))
	model.Mode = types.StringValue(info.Mode)
	model.Owner = types.StringValue(info.Owner)
	model.Group = types.StringValue(info.Group)
	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}
