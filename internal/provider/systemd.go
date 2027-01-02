package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/action"
	actschema "github.com/hashicorp/terraform-plugin-framework/action/schema"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-linux/internal/system"
)

var (
	_ resource.ResourceWithConfigure      = (*systemdUnitResource)(nil)
	_ resource.ResourceWithImportState    = (*systemdUnitResource)(nil)
	_ resource.ResourceWithValidateConfig = (*systemdUnitResource)(nil)
)

// triggerActions are the systemctl commands a change of triggers can run.
var triggerActions = []string{
	"restart",
	"reload",
	"reload-or-restart",
	"try-restart",
	"try-reload-or-restart",
}

// newSystemdUnitResource returns the linux_systemd_unit resource.
func newSystemdUnitResource() *systemdUnitResource {
	return &systemdUnitResource{}
}

type systemdUnitResource struct {
	resourceBase
}

type systemdUnitModel struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	Enabled         types.Bool   `tfsdk:"enabled"`
	Active          types.Bool   `tfsdk:"active"`
	Masked          types.Bool   `tfsdk:"masked"`
	DaemonReload    types.Bool   `tfsdk:"daemon_reload"`
	Triggers        types.Map    `tfsdk:"triggers"`
	TriggerAction   types.String `tfsdk:"trigger_action"`
	RevertOnDestroy types.Bool   `tfsdk:"revert_on_destroy"`
}

func (r *systemdUnitResource) Metadata(
	_ context.Context,
	req resource.MetadataRequest,
	resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_systemd_unit"
}

func (r *systemdUnitResource) Schema(
	_ context.Context,
	_ resource.SchemaRequest,
	resp *resource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages the state of a systemd unit: whether it is enabled, running or masked. " +
			"Attributes left unset are not managed. Use `triggers` to restart the unit when its " +
			"configuration changes.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Name of the unit.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			attrName: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Name of the unit, such as `nginx.service`. Without a suffix, systemd assumes `.service`.",
				Validators:          []validator.String{unitNameValidator},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"enabled": schema.BoolAttribute{
				Optional:            true,
				MarkdownDescription: "Whether the unit starts at boot (`systemctl enable`/`disable`).",
			},
			"active": schema.BoolAttribute{
				Optional:            true,
				MarkdownDescription: "Whether the unit is running (`systemctl start`/`stop`).",
			},
			"masked": schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Whether the unit is masked, which prevents it from starting at all (`systemctl " +
					"mask`/`unmask`).",
			},
			"daemon_reload": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Run `systemctl daemon-reload` before changing the unit, to pick up changed unit files. " +
					"Defaults to `false`.",
			},
			attrTriggers: schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Arbitrary values that run `trigger_action` on the " +
					"unit when they change, unless the unit is " +
					"stopped. " +
					"For instance `{ config = linux_file.config.sha256 }`. When the resource is created with " +
					"triggers, the action runs if the unit was already running.",
			},
			"trigger_action": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString("restart"),
				MarkdownDescription: "systemctl command run when `triggers` change: `restart`, `reload`, `reload-or-restart`, " +
					"`try-restart` or `try-reload-or-restart`. Defaults to `restart`.",
				Validators: []validator.String{stringvalidator.OneOf(triggerActions...)},
			},
			"revert_on_destroy": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "On destroy, stop, disable and unmask the unit as " +
					"far as this resource started, enabled or " +
					"masked it. Otherwise destroying leaves the unit as it is. Defaults to `false`.",
			},
		},
	}
}

func (r *systemdUnitResource) ValidateConfig(
	ctx context.Context,
	req resource.ValidateConfigRequest,
	resp *resource.ValidateConfigResponse,
) {
	var cfg systemdUnitModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || !cfg.Masked.ValueBool() {
		return
	}

	if cfg.Enabled.ValueBool() {
		resp.Diagnostics.AddAttributeError(
			path.Root("enabled"),
			"Conflicting configuration",
			"A masked unit cannot be enabled.",
		)
	}

	if cfg.Active.ValueBool() {
		resp.Diagnostics.AddAttributeError(
			path.Root("active"),
			"Conflicting configuration",
			"A masked unit cannot be active.",
		)
	}
}

func (r *systemdUnitResource) Create(
	ctx context.Context,
	req resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	var plan systemdUnitModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.apply(ctx, &plan, nil, resp.Diagnostics.AddWarning); err != nil {
		resp.Diagnostics.AddError("Cannot configure unit", err.Error())

		return
	}

	plan.ID = plan.Name
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *systemdUnitResource) Read(
	ctx context.Context,
	req resource.ReadRequest,
	resp *resource.ReadResponse,
) {
	var state systemdUnitModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	status, err := r.client.UnitStatus(ctx, state.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read unit", err.Error())

		return
	}

	if !status.Exists() && !status.Masked() {
		resp.State.RemoveResource(ctx)

		return
	}

	// Only the attributes the configuration manages are refreshed.
	if !state.Enabled.IsNull() && status.CanBeEnabled() {
		state.Enabled = types.BoolValue(status.Enabled())
	}

	if !state.Active.IsNull() {
		state.Active = types.BoolValue(status.Active())
	}

	if !state.Masked.IsNull() {
		state.Masked = types.BoolValue(status.Masked())
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *systemdUnitResource) Update(
	ctx context.Context,
	req resource.UpdateRequest,
	resp *resource.UpdateResponse,
) {
	var plan, state systemdUnitModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.apply(ctx, &plan, &state, resp.Diagnostics.AddWarning); err != nil {
		resp.Diagnostics.AddError("Cannot configure unit", err.Error())

		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *systemdUnitResource) Delete(
	ctx context.Context,
	req resource.DeleteRequest,
	resp *resource.DeleteResponse,
) {
	var state systemdUnitModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !state.RevertOnDestroy.ValueBool() {
		return
	}

	name := state.Name.ValueString()
	status, err := r.client.UnitStatus(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read unit", err.Error())

		return
	}

	var commands []string
	if state.Masked.ValueBool() && status.Masked() {
		commands = append(commands, "unmask")
	}

	if state.Active.ValueBool() && status.Active() {
		commands = append(commands, "stop")
	}

	if state.Enabled.ValueBool() && status.Enabled() {
		commands = append(commands, "disable")
	}

	for _, command := range commands {
		if err := r.client.Systemctl(ctx, command, name); err != nil {
			resp.Diagnostics.AddError("Cannot revert unit", err.Error())

			return
		}
	}
}

func (r *systemdUnitResource) ImportState(
	ctx context.Context,
	req resource.ImportStateRequest,
	resp *resource.ImportStateResponse,
) {
	status, err := r.client.UnitStatus(ctx, req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read unit", err.Error())

		return
	}

	if !status.Exists() && !status.Masked() {
		resp.Diagnostics.AddError(
			"Unit not found",
			fmt.Sprintf("systemd does not know the unit %q.", req.ID),
		)

		return
	}

	state := systemdUnitModel{
		ID:              types.StringValue(req.ID),
		Name:            types.StringValue(req.ID),
		Active:          types.BoolValue(status.Active()),
		Masked:          types.BoolValue(status.Masked()),
		DaemonReload:    types.BoolValue(false),
		Triggers:        types.MapNull(types.StringType),
		TriggerAction:   types.StringValue("restart"),
		RevertOnDestroy: types.BoolValue(false),
		Enabled:         types.BoolNull(),
	}
	if status.CanBeEnabled() {
		state.Enabled = types.BoolValue(status.Enabled())
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

var errUnknownSystemdUnit = errors.New("systemd does not know the unit")

// apply brings the unit to the planned state. prior is nil on creation.
func (r *systemdUnitResource) apply(
	ctx context.Context,
	plan *systemdUnitModel,
	prior *systemdUnitModel,
	addWarning func(string, string),
) error {
	name := plan.Name.ValueString()
	if plan.DaemonReload.ValueBool() {
		if err := r.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
	}

	status, err := r.unitStatus(ctx, name)
	if err != nil {
		return err
	}

	status, done, err := r.applyMaskState(ctx, name, plan, status)
	if err != nil || done {
		return err
	}

	if !status.Exists() {
		slog.WarnContext(ctx, "systemd unit not found", "unit", name)

		return fmt.Errorf(
			"%w %s; if its unit file was just written, set daemon_reload = true",
			errUnknownSystemdUnit,
			name,
		)
	}

	if err := r.applyEnabledState(ctx, name, plan, status, addWarning); err != nil {
		return err
	}

	started, err := r.applyActiveState(ctx, name, plan, status)
	if err != nil {
		return err
	}

	// A unit that was just started already runs with the new configuration.
	running := plan.Active.ValueBool() || (plan.Active.IsNull() && status.Active())
	triggered := len(plan.Triggers.Elements()) > 0 &&
		(prior == nil || !plan.Triggers.Equal(prior.Triggers))
	if triggered && running && !started {
		return r.systemctl(ctx, plan.TriggerAction.ValueString(), name)
	}

	return nil
}

func (r *systemdUnitResource) systemctl(
	ctx context.Context,
	command string,
	units ...string,
) error {
	if err := r.client.Systemctl(ctx, command, units...); err != nil {
		slog.WarnContext(ctx, "systemctl failed", "command", command, "units", units, "err", err)

		return fmt.Errorf("running systemctl %s: %w", command, err)
	}

	return nil
}

func (r *systemdUnitResource) unitStatus(
	ctx context.Context,
	name string,
) (*system.UnitStatus, error) {
	status, err := r.client.UnitStatus(ctx, name)
	if err != nil {
		slog.WarnContext(ctx, "reading systemd unit status failed", "unit", name, "err", err)

		return nil, fmt.Errorf("reading unit %s: %w", name, err)
	}

	return status, nil
}

func (r *systemdUnitResource) applyMaskState(
	ctx context.Context,
	name string,
	plan *systemdUnitModel,
	status *system.UnitStatus,
) (*system.UnitStatus, bool, error) {
	if plan.Masked.IsNull() || plan.Masked.ValueBool() == status.Masked() {
		return status, plan.Masked.ValueBool(), nil
	}

	if plan.Masked.ValueBool() {
		if status.Active() {
			if err := r.systemctl(ctx, "stop", name); err != nil {
				return nil, true, err
			}
		}

		return nil, true, r.systemctl(ctx, "mask", name)
	}

	if err := r.systemctl(ctx, "unmask", name); err != nil {
		return nil, true, err
	}

	refreshed, err := r.unitStatus(ctx, name)

	return refreshed, false, err
}

func (r *systemdUnitResource) applyEnabledState(
	ctx context.Context,
	name string,
	plan *systemdUnitModel,
	status *system.UnitStatus,
	addWarning func(string, string),
) error {
	if plan.Enabled.IsNull() || plan.Enabled.ValueBool() == status.Enabled() {
		return nil
	}

	if !status.CanBeEnabled() {
		addWarning(
			"Unit cannot be enabled or disabled",
			fmt.Sprintf(
				"%s is %s: systemctl enable and disable have no effect on it.",
				name,
				status.UnitFileState,
			),
		)

		return nil
	}

	command := "disable"
	if plan.Enabled.ValueBool() {
		command = "enable"
	}

	return r.systemctl(ctx, command, name)
}

func (r *systemdUnitResource) applyActiveState(
	ctx context.Context,
	name string,
	plan *systemdUnitModel,
	status *system.UnitStatus,
) (bool, error) {
	if plan.Active.IsNull() || plan.Active.ValueBool() == status.Active() {
		return false, nil
	}

	command := "stop"
	started := false
	if plan.Active.ValueBool() {
		command, started = "start", true
	}

	return started, r.systemctl(ctx, command, name)
}

var _ datasource.DataSourceWithConfigure = (*systemdUnitDataSource)(nil)

// newSystemdUnitDataSource returns the linux_systemd_unit data source.
func newSystemdUnitDataSource() *systemdUnitDataSource {
	return &systemdUnitDataSource{}
}

type systemdUnitDataSource struct {
	dataSourceBase
}

type systemdUnitDataModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	Exists        types.Bool   `tfsdk:"exists"`
	Enabled       types.Bool   `tfsdk:"enabled"`
	Active        types.Bool   `tfsdk:"active"`
	Masked        types.Bool   `tfsdk:"masked"`
	LoadState     types.String `tfsdk:"load_state"`
	ActiveState   types.String `tfsdk:"active_state"`
	SubState      types.String `tfsdk:"sub_state"`
	UnitFileState types.String `tfsdk:"unit_file_state"`
}

func (d *systemdUnitDataSource) Metadata(
	_ context.Context,
	req datasource.MetadataRequest,
	resp *datasource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_systemd_unit"
}

func (d *systemdUnitDataSource) Schema(
	_ context.Context,
	_ datasource.SchemaRequest,
	resp *datasource.SchemaResponse,
) {
	resp.Schema = dsschema.Schema{
		MarkdownDescription: "Reads the state of a systemd unit.",
		Attributes: map[string]dsschema.Attribute{
			"id": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Name of the unit.",
			},
			attrName: dsschema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Name of the unit, such as `nginx.service`.",
				Validators:          []validator.String{unitNameValidator},
			},
			attrExists: dsschema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether systemd knows the unit.",
			},
			"enabled": dsschema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether the unit starts at boot.",
			},
			"active": dsschema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether the unit is running.",
			},
			"masked": dsschema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether the unit is masked.",
			},
			"load_state": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`LoadState` property, such as `loaded` or `not-found`.",
			},
			"active_state": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`ActiveState` property, such as `active` or `failed`.",
			},
			"sub_state": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`SubState` property, such as `running` or `dead`.",
			},
			"unit_file_state": dsschema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`UnitFileState` property, such as `enabled` or `static`.",
			},
		},
	}
}

func (d *systemdUnitDataSource) Read(
	ctx context.Context,
	req datasource.ReadRequest,
	resp *datasource.ReadResponse,
) {
	var model systemdUnitDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	status, err := d.client.UnitStatus(ctx, model.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read unit", err.Error())

		return
	}

	model.ID = model.Name
	model.Exists = types.BoolValue(status.Exists())
	model.Enabled = types.BoolValue(status.Enabled())
	model.Active = types.BoolValue(status.Active())
	model.Masked = types.BoolValue(status.Masked())
	model.LoadState = types.StringValue(status.LoadState)
	model.ActiveState = types.StringValue(status.ActiveState)
	model.SubState = types.StringValue(status.SubState)
	model.UnitFileState = types.StringValue(status.UnitFileState)
	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}

var (
	_ action.ActionWithConfigure      = (*systemctlAction)(nil)
	_ action.ActionWithValidateConfig = (*systemctlAction)(nil)
)

// systemctlCommands are the commands the linux_systemctl action runs.
var systemctlCommands = []string{
	"start",
	"stop",
	"restart",
	"reload",
	"reload-or-restart",
	"try-restart",
	"try-reload-or-restart",
	"enable",
	"disable",
	"mask",
	"unmask",
	"daemon-reload",
}

// newSystemctlAction returns the linux_systemctl action.
func newSystemctlAction() *systemctlAction {
	return &systemctlAction{}
}

type systemctlAction struct {
	actionBase
}

type systemctlActionModel struct {
	Command types.String `tfsdk:"command"`
	Unit    types.String `tfsdk:"unit"`
}

func (a *systemctlAction) Metadata(
	_ context.Context,
	req action.MetadataRequest,
	resp *action.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_systemctl"
}

func (a *systemctlAction) Schema(
	_ context.Context,
	_ action.SchemaRequest,
	resp *action.SchemaResponse,
) {
	resp.Schema = actschema.Schema{
		MarkdownDescription: "Runs a systemctl command, such as restarting a service " +
			"after its configuration changed. Requires " +
			"Terraform 1.14 or later.",
		Attributes: map[string]actschema.Attribute{
			attrCommand: actschema.StringAttribute{
				Required: true,
				MarkdownDescription: "systemctl command: " + strings.Join(
					quoteAll(systemctlCommands),
					", ",
				) + ".",
				Validators: []validator.String{
					stringvalidator.OneOf(systemctlCommands...),
				},
			},
			"unit": actschema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Unit the command applies to. Required, except for `daemon-reload`.",
				Validators:          []validator.String{unitNameValidator},
			},
		},
	}
}

func (a *systemctlAction) ValidateConfig(
	ctx context.Context,
	req action.ValidateConfigRequest,
	resp *action.ValidateConfigResponse,
) {
	var model systemctlActionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() || model.Command.IsUnknown() || model.Unit.IsUnknown() {
		return
	}

	switch daemonReload := model.Command.ValueString() == "daemon-reload"; {
	case daemonReload && !model.Unit.IsNull():
		resp.Diagnostics.AddAttributeError(
			path.Root("unit"),
			"Unexpected unit",
			"daemon-reload does not apply to a unit.",
		)
	case !daemonReload && model.Unit.IsNull():
		resp.Diagnostics.AddAttributeError(
			path.Root("unit"),
			"Missing unit",
			model.Command.ValueString()+" requires a unit.",
		)
	}
}

func (a *systemctlAction) Invoke(
	ctx context.Context,
	req action.InvokeRequest,
	resp *action.InvokeResponse,
) {
	var model systemctlActionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var units []string
	if !model.Unit.IsNull() {
		units = append(units, model.Unit.ValueString())
	}

	if err := a.client.Systemctl(ctx, model.Command.ValueString(), units...); err != nil {
		resp.Diagnostics.AddError("systemctl failed", err.Error())

		return
	}

	resp.SendProgress(action.InvokeProgressEvent{
		Message: strings.TrimSpace(
			"systemctl " + model.Command.ValueString() + " " + model.Unit.ValueString(),
		),
	})
}

func quoteAll(values []string) []string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = "`" + v + "`"
	}

	return quoted
}
