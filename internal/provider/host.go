package provider

import (
	"context"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ resource.ResourceWithConfigure = (*hostnameResource)(nil)

// newHostnameResource returns the linux_hostname resource.
func newHostnameResource() *hostnameResource {
	return &hostnameResource{}
}

type hostnameResource struct {
	resourceBase
}

type hostnameModel struct {
	ID   types.String `tfsdk:"id"`
	Name types.String `tfsdk:"name"`
}

func (r *hostnameResource) Metadata(
	_ context.Context,
	req resource.MetadataRequest,
	resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_hostname"
}

func (r *hostnameResource) Schema(
	_ context.Context,
	_ resource.SchemaRequest,
	resp *resource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Sets the host name, now and after reboots, with " +
			"`hostnamectl` when available and `/etc/hostname` " +
			"otherwise. " +
			"`/etc/hosts` is not changed. Destroying the resource leaves the host name as it is.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Always `hostname`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			attrName: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Host name, such as `web-1` or `web-1.example.com`.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(
						regexp.MustCompile(
							`^[A-Za-z0-9]([A-Za-z0-9-]{0,62})(\.[A-Za-z0-9]([A-Za-z0-9-]{0,62}))*$`,
						),
						"must be a valid host name",
					),
				},
			},
		},
	}
}

func (r *hostnameResource) Create(
	ctx context.Context,
	req resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	var plan hostnameModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.client.SetHostname(ctx, plan.Name.ValueString()); err != nil {
		resp.Diagnostics.AddError("Cannot set host name", err.Error())

		return
	}

	plan.ID = types.StringValue("hostname")
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *hostnameResource) Read(
	ctx context.Context,
	req resource.ReadRequest,
	resp *resource.ReadResponse,
) {
	var state hostnameModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	current, persisted, err := r.client.Hostname(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read host name", err.Error())

		return
	}

	switch name := state.Name.ValueString(); {
	case current != name:
		state.Name = types.StringValue(current)
	case persisted != "" && persisted != name:
		// The name would change on the next reboot.
		state.Name = types.StringValue(persisted)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *hostnameResource) Update(
	ctx context.Context,
	req resource.UpdateRequest,
	resp *resource.UpdateResponse,
) {
	var plan hostnameModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.client.SetHostname(ctx, plan.Name.ValueString()); err != nil {
		resp.Diagnostics.AddError("Cannot set host name", err.Error())

		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *hostnameResource) Delete(
	context.Context,
	resource.DeleteRequest,
	*resource.DeleteResponse,
) {
	// A host always has a name: it is left as it is.
}

var _ datasource.DataSourceWithConfigure = (*hostDataSource)(nil)

// newHostDataSource returns the linux_host data source.
func newHostDataSource() *hostDataSource {
	return &hostDataSource{}
}

type hostDataSource struct {
	dataSourceBase
}

type hostDataModel struct {
	ID                types.String `tfsdk:"id"`
	Hostname          types.String `tfsdk:"hostname"`
	KernelRelease     types.String `tfsdk:"kernel_release"`
	Architecture      types.String `tfsdk:"architecture"`
	OSID              types.String `tfsdk:"os_id"`
	OSIDLike          types.String `tfsdk:"os_id_like"`
	OSName            types.String `tfsdk:"os_name"`
	OSPrettyName      types.String `tfsdk:"os_pretty_name"`
	OSVersionID       types.String `tfsdk:"os_version_id"`
	OSVersionCodename types.String `tfsdk:"os_version_codename"`
	InitSystem        types.String `tfsdk:"init_system"`
	PackageManager    types.String `tfsdk:"package_manager"`
	MachineID         types.String `tfsdk:"machine_id"`
	CPUCount          types.Int64  `tfsdk:"cpu_count"`
	MemoryTotal       types.Int64  `tfsdk:"memory_total"`
}

func (d *hostDataSource) Metadata(
	_ context.Context,
	req datasource.MetadataRequest,
	resp *datasource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_host"
}

func (d *hostDataSource) Schema(
	_ context.Context,
	_ datasource.SchemaRequest,
	resp *datasource.SchemaResponse,
) {
	computed := func(description string) dsschema.StringAttribute {
		return dsschema.StringAttribute{Computed: true, MarkdownDescription: description}
	}
	resp.Schema = dsschema.Schema{
		MarkdownDescription: "Facts about the host, like Ansible facts or Salt grains: " +
			"operating system, kernel, architecture, " +
			"resources.",
		Attributes: map[string]dsschema.Attribute{
			"id":             computed("Machine ID, or host name when the host has none."),
			"hostname":       computed("Host name."),
			"kernel_release": computed("Kernel release (`uname -r`)."),
			"architecture": computed(
				"Machine architecture (`uname -m`), such as `x86_64` or `aarch64`.",
			),
			"os_id": computed(
				"`ID` from `/etc/os-release`, such as `debian`, `ubuntu`, `rhel` or `alpine`.",
			),
			"os_id_like": computed(
				"`ID_LIKE` from `/etc/os-release`: related distributions, such as `debian` for Ubuntu.",
			),
			"os_name":        computed("`NAME` from `/etc/os-release`."),
			"os_pretty_name": computed("`PRETTY_NAME` from `/etc/os-release`."),
			"os_version_id": computed(
				"`VERSION_ID` from `/etc/os-release`, such as `12` or `24.04`.",
			),
			"os_version_codename": computed(
				"`VERSION_CODENAME` from `/etc/os-release`, such as `bookworm`.",
			),
			"init_system": computed("`systemd`, or the name of the process 1."),
			"package_manager": computed(
				"Package manager used by `linux_package`: `apt`, `dnf`, `yum`, `zypper`, `apk`, `pacman`, or empty.",
			),
			"machine_id": computed("Content of `/etc/machine-id`."),
			"cpu_count": dsschema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "Number of processors available.",
			},
			"memory_total": dsschema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "Total memory, in bytes.",
			},
		},
	}
}

func (d *hostDataSource) Read(
	ctx context.Context,
	_ datasource.ReadRequest,
	resp *datasource.ReadResponse,
) {
	facts, err := d.client.Facts(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Cannot gather facts", err.Error())

		return
	}

	machineID := facts.MachineID
	if machineID == "" {
		machineID = facts.Hostname
	}

	resp.Diagnostics.Append(
		resp.State.Set(
			ctx,
			hostDataModel{
				ID:                types.StringValue(machineID),
				Hostname:          types.StringValue(facts.Hostname),
				KernelRelease:     types.StringValue(facts.KernelRelease),
				Architecture:      types.StringValue(facts.Architecture),
				OSID:              types.StringValue(facts.OSID),
				OSIDLike:          types.StringValue(facts.OSIDLike),
				OSName:            types.StringValue(facts.OSName),
				OSPrettyName:      types.StringValue(facts.OSPrettyName),
				OSVersionID:       types.StringValue(facts.OSVersionID),
				OSVersionCodename: types.StringValue(facts.OSVersionCodename),
				InitSystem:        types.StringValue(facts.InitSystem),
				PackageManager:    types.StringValue(facts.PackageManager),
				MachineID:         types.StringValue(facts.MachineID),
				CPUCount:          types.Int64Value(facts.CPUCount),
				MemoryTotal:       types.Int64Value(facts.MemoryTotal),
			},
		)...,
	)
}
