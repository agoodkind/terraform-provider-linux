package provider

import (
	"context"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	providerschema "github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/agoodkind/terraform-provider-linux/internal/system"
	"github.com/agoodkind/terraform-provider-linux/internal/transport"
)

func TestAccFile(t *testing.T) {
	p := testPath("conf/app.conf")
	cleanupRemoteDir(t, path.Dir(p))
	config := func(content, mode string) string {
		return fmt.Sprintf(
			`
resource "linux_file" "test" {
  path    = %q
  content = %q
  mode    = %q
}
`,
			p,
			content,
			mode,
		)
	}

	resource.Test(
		t,
		resource.TestCase{
			PreCheck:                 func() { testAccPreCheckLinux(t) },
			ProtoV6ProviderFactories: testAccProviders,
			CheckDestroy:             checkRemoteMissing(t, p),
			Steps: []resource.TestStep{
				{
					Config: config("hello\n", "640"),
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckResourceAttr("linux_file.test", "id", p),
						resource.TestCheckResourceAttr("linux_file.test", "mode", "640"),
						resource.TestCheckResourceAttr(
							"linux_file.test",
							"sha256",
							"5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03",
						),
						resource.TestCheckResourceAttrSet("linux_file.test", "owner"),
						resource.TestCheckResourceAttrSet("linux_file.test", "group"),
						checkRemoteFile(t, p, "hello\n", "0640"),
					),
				},
				{
					Config: config("hello again\n", "0600"),
					Check:  checkRemoteFile(t, p, "hello again\n", "0600"),
				},
				{
					// A change made outside of Terraform shows in the plan.
					PreConfig: func() {
						err := testClient(t).WriteFile(
							context.Background(),
							p,
							strings.NewReader("tampered\n"),
							system.Attributes{Mode: "0600"},
							false,
						)
						if err != nil {
							t.Fatal(err)
						}
					},
					Config:             config("hello again\n", "0600"),
					PlanOnly:           true,
					ExpectNonEmptyPlan: true,
				},
				{
					Config: config("hello again\n", "0600"),
					Check:  checkRemoteFile(t, p, "hello again\n", "0600"),
				},
				{
					ResourceName:            "linux_file.test",
					ImportState:             true,
					ImportStateId:           p,
					ImportStateVerify:       true,
					ImportStateVerifyIgnore: []string{"create_parents"},
				},
			},
		},
	)
}

func TestAccFileBase64(t *testing.T) {
	p := testPath("blob.bin")
	cleanupRemoteDir(t, p)
	resource.Test(
		t,
		resource.TestCase{
			PreCheck:                 func() { testAccPreCheckLinux(t) },
			ProtoV6ProviderFactories: testAccProviders,
			CheckDestroy:             checkRemoteMissing(t, p),
			Steps: []resource.TestStep{
				{
					Config: fmt.Sprintf(
						`
resource "linux_file" "test" {
  path           = %q
  content_base64 = "AAEC/w=="
}
`,
						p,
					),
					Check: checkRemoteFile(t, p, "\x00\x01\x02\xff", "0644"),
				},
			},
		},
	)
}

type fakeFileEntry struct {
	content []byte
	mode    string
}

type fakeFileRunner struct {
	files map[string]*fakeFileEntry
}

func newFakeFileRunner() *fakeFileRunner {
	return &fakeFileRunner{files: make(map[string]*fakeFileEntry)}
}

var (
	fakePathPattern  = regexp.MustCompile(`(?m)^p=([^\n]+)$`)
	fakeChmodPattern = regexp.MustCompile(`chmod -- ([^\s]+)`)
)

func unquoteShellWord(word string) string {
	trimmed := strings.TrimSpace(word)
	if len(trimmed) >= 2 && trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'' {
		return strings.ReplaceAll(trimmed[1:len(trimmed)-1], `'\''`, `'`)
	}

	return trimmed
}

func (f *fakeFileRunner) Run(
	_ context.Context,
	script string,
	stdin io.Reader,
) (*transport.Result, error) {
	if strings.Contains(script, "exec rm -f -- ") {
		_, rawPath, _ := strings.Cut(script, "exec rm -f -- ")
		delete(f.files, unquoteShellWord(rawPath))

		return &transport.Result{}, nil
	}

	match := fakePathPattern.FindStringSubmatch(script)
	if len(match) != 2 {
		return nil, fmt.Errorf("unexpected script without path: %s", script)
	}

	filePath := unquoteShellWord(match[1])

	switch {
	case strings.Contains(script, "mktemp"):
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}

		mode := "0644"
		if chmodMatch := fakeChmodPattern.FindStringSubmatch(script); len(chmodMatch) == 2 {
			mode = unquoteShellWord(chmodMatch[1])
		}

		f.files[filePath] = &fakeFileEntry{content: data, mode: mode}

		return &transport.Result{}, nil

	case strings.Contains(script, "stat -c"):
		entry, ok := f.files[filePath]
		if !ok {
			return nil, &transport.ExitError{Result: &transport.Result{ExitCode: 44}}
		}

		out := fmt.Sprintf("regular file|%s|root|0|root|0|%d\n", entry.mode, len(entry.content))

		return &transport.Result{Stdout: []byte(out)}, nil

	case strings.Contains(script, "sha256sum"):
		entry, ok := f.files[filePath]
		if !ok {
			return nil, &transport.ExitError{Result: &transport.Result{ExitCode: 44}}
		}

		out := sha256Hex(entry.content) + "  -\n"

		return &transport.Result{Stdout: []byte(out)}, nil

	case strings.Contains(script, "exec cat --"):
		entry, ok := f.files[filePath]
		if !ok {
			return nil, &transport.ExitError{Result: &transport.Result{ExitCode: 44}}
		}

		return &transport.Result{Stdout: append([]byte(nil), entry.content...)}, nil

	case strings.Contains(script, "chmod --"):
		entry, ok := f.files[filePath]
		if !ok {
			return nil, &transport.ExitError{Result: &transport.Result{ExitCode: 44}}
		}

		if chmodMatch := fakeChmodPattern.FindStringSubmatch(script); len(chmodMatch) == 2 {
			entry.mode = unquoteShellWord(chmodMatch[1])
		}

		return &transport.Result{}, nil
	}

	return nil, fmt.Errorf("unhandled fake runner script: %s", script)
}

func (*fakeFileRunner) Close() error { return nil }

func (*fakeFileRunner) String() string { return "fake" }

type fakeFileProvider struct {
	runner transport.Runner
}

func (*fakeFileProvider) Metadata(
	_ context.Context,
	_ fwprovider.MetadataRequest,
	resp *fwprovider.MetadataResponse,
) {
	resp.TypeName = "linux"
}

func (*fakeFileProvider) Schema(
	_ context.Context,
	_ fwprovider.SchemaRequest,
	resp *fwprovider.SchemaResponse,
) {
	resp.Schema = providerschema.Schema{}
}

func (p *fakeFileProvider) Configure(
	_ context.Context,
	_ fwprovider.ConfigureRequest,
	resp *fwprovider.ConfigureResponse,
) {
	resp.ResourceData = system.New(p.runner)
}

func (*fakeFileProvider) Resources(context.Context) []func() fwresource.Resource {
	return []func() fwresource.Resource{func() fwresource.Resource { return newFileResource() }}
}

func (*fakeFileProvider) DataSources(context.Context) []func() datasource.DataSource {
	return nil
}

func newTestFileServer(t *testing.T, runner transport.Runner) tfprotov6.ProviderServer {
	t.Helper()

	server, err := providerserver.NewProtocol6WithError(&fakeFileProvider{runner: runner})()
	if err != nil {
		t.Fatalf("create provider server: %v", err)
	}

	emptyCfg, err := tfprotov6.NewDynamicValue(
		tftypes.Object{AttributeTypes: map[string]tftypes.Type{}},
		tftypes.NewValue(
			tftypes.Object{AttributeTypes: map[string]tftypes.Type{}},
			map[string]tftypes.Value{},
		),
	)
	if err != nil {
		t.Fatalf("encode provider config: %v", err)
	}

	cfgResp, err := server.ConfigureProvider(
		context.Background(),
		&tfprotov6.ConfigureProviderRequest{Config: &emptyCfg},
	)
	if err != nil {
		t.Fatalf("configure provider: %v", err)
	}

	assertNoProtoErrors(t, cfgResp.Diagnostics)

	return server
}

func fileObjectType() tftypes.Object {
	return tftypes.Object{
		AttributeTypes: map[string]tftypes.Type{
			"id":                      tftypes.String,
			"path":                    tftypes.String,
			"content":                 tftypes.String,
			"content_base64":          tftypes.String,
			contentWOAttribute:        tftypes.String,
			contentWOVersionAttribute: tftypes.Number,
			"mode":                    tftypes.String,
			"owner":                   tftypes.String,
			"group":                   tftypes.String,
			"create_parents":          tftypes.Bool,
			"sha256":                  tftypes.String,
		},
	}
}

func encodeFileValue(t *testing.T, attrs map[string]tftypes.Value) *tfprotov6.DynamicValue {
	t.Helper()

	objType := fileObjectType()
	full := make(map[string]tftypes.Value, len(objType.AttributeTypes))

	for name, attrType := range objType.AttributeTypes {
		if val, ok := attrs[name]; ok {
			full[name] = val
		} else {
			full[name] = tftypes.NewValue(attrType, nil)
		}
	}

	encoded, err := tfprotov6.NewDynamicValue(objType, tftypes.NewValue(objType, full))
	if err != nil {
		t.Fatalf("encode file value: %v", err)
	}

	return &encoded
}

func decodeFileValue(t *testing.T, dyn *tfprotov6.DynamicValue) map[string]tftypes.Value {
	t.Helper()

	val, err := dyn.Unmarshal(fileObjectType())
	if err != nil {
		t.Fatalf("decode file value: %v", err)
	}

	var attrs map[string]tftypes.Value
	if err := val.As(&attrs); err != nil {
		t.Fatalf("extract file attributes: %v", err)
	}

	return attrs
}

func nullFileValue(t *testing.T) *tfprotov6.DynamicValue {
	t.Helper()

	objType := fileObjectType()
	encoded, err := tfprotov6.NewDynamicValue(objType, tftypes.NewValue(objType, nil))
	if err != nil {
		t.Fatalf("encode null file value: %v", err)
	}

	return &encoded
}

func assertNoProtoErrors(t *testing.T, diags []*tfprotov6.Diagnostic) {
	t.Helper()

	for _, diagItem := range diags {
		if diagItem.Severity == tfprotov6.DiagnosticSeverityError {
			t.Fatalf("unexpected error diagnostic: %s: %s", diagItem.Summary, diagItem.Detail)
		}
	}
}

func assertStringAttr(t *testing.T, attrs map[string]tftypes.Value, key, want string) {
	t.Helper()

	val := attrs[key]
	if val.IsNull() || !val.IsKnown() {
		t.Fatalf("%s is null or unknown, want %q", key, want)
	}

	var got string
	if err := val.As(&got); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}

	if got != want {
		t.Fatalf("%s = %q, want %q", key, got, want)
	}
}

func assertNullContentAttrs(t *testing.T, attrs map[string]tftypes.Value) {
	t.Helper()

	for _, key := range []string{"content", "content_base64", contentWOAttribute} {
		if !attrs[key].IsNull() {
			t.Fatalf("%s must be null in state, got %s", key, attrs[key].String())
		}
	}
}

func TestFileWriteOnlyLifecycle(t *testing.T) {
	ctx := context.Background()
	runner := newFakeFileRunner()
	server := newTestFileServer(t, runner)
	filePath := "/etc/msmtprc"
	valueV1 := "account default\nhost mail.example.test\n"
	valueV2 := "account default\nhost relay.example.test\n"

	cfgV1 := encodeFileValue(
		t,
		map[string]tftypes.Value{
			"path":                    tftypes.NewValue(tftypes.String, filePath),
			contentWOAttribute:        tftypes.NewValue(tftypes.String, valueV1),
			contentWOVersionAttribute: tftypes.NewValue(tftypes.Number, 1),
			"mode":                    tftypes.NewValue(tftypes.String, "0600"),
		},
	)

	// Step 1: Plan create in write-only mode -> sha256 unknown, content_wo null in plan.
	planCreate, err := server.PlanResourceChange(
		ctx,
		&tfprotov6.PlanResourceChangeRequest{
			TypeName:   "linux_file",
			PriorState: nullFileValue(t),
			ProposedNewState: encodeFileValue(
				t,
				map[string]tftypes.Value{
					"path":                    tftypes.NewValue(tftypes.String, filePath),
					contentWOVersionAttribute: tftypes.NewValue(tftypes.Number, 1),
					"mode":                    tftypes.NewValue(tftypes.String, "0600"),
					"create_parents":          tftypes.NewValue(tftypes.Bool, true),
					"id": tftypes.NewValue(
						tftypes.String,
						tftypes.UnknownValue,
					),
					"owner": tftypes.NewValue(
						tftypes.String,
						tftypes.UnknownValue,
					),
					"group": tftypes.NewValue(
						tftypes.String,
						tftypes.UnknownValue,
					),
					"sha256": tftypes.NewValue(
						tftypes.String,
						tftypes.UnknownValue,
					),
				},
			),
			Config: cfgV1,
		},
	)
	if err != nil {
		t.Fatalf("plan create: %v", err)
	}

	assertNoProtoErrors(t, planCreate.Diagnostics)

	plannedAttrs := decodeFileValue(t, planCreate.PlannedState)
	if plannedAttrs["sha256"].IsKnown() {
		t.Fatalf(
			"planned sha256 on create must be unknown, got %s",
			plannedAttrs["sha256"].String(),
		)
	}

	assertNullContentAttrs(t, plannedAttrs)

	// Step 2: Apply create -> writes file, state omits content_wo/content/content_base64, sets sha256.
	applyCreate, err := server.ApplyResourceChange(
		ctx,
		&tfprotov6.ApplyResourceChangeRequest{
			TypeName:       "linux_file",
			PriorState:     nullFileValue(t),
			PlannedState:   planCreate.PlannedState,
			Config:         cfgV1,
			PlannedPrivate: planCreate.PlannedPrivate,
		},
	)
	if err != nil {
		t.Fatalf("apply create: %v", err)
	}

	assertNoProtoErrors(t, applyCreate.Diagnostics)

	entry := runner.files[filePath]
	if entry == nil || string(entry.content) != valueV1 || entry.mode != "0600" {
		t.Fatalf("unexpected file on disk after create: %+v", entry)
	}

	stateV1 := decodeFileValue(t, applyCreate.NewState)
	assertNullContentAttrs(t, stateV1)
	assertStringAttr(t, stateV1, "sha256", sha256Hex([]byte(valueV1)))

	// Step 3: Read + steady-state plan with unchanged content_wo_version = 1 -> zero drift.
	readSteady, err := server.ReadResource(
		ctx,
		&tfprotov6.ReadResourceRequest{
			TypeName:     "linux_file",
			CurrentState: applyCreate.NewState,
			Private:      applyCreate.Private,
		},
	)
	if err != nil {
		t.Fatalf("read steady: %v", err)
	}

	assertNoProtoErrors(t, readSteady.Diagnostics)
	assertNullContentAttrs(t, decodeFileValue(t, readSteady.NewState))

	planSteady, err := server.PlanResourceChange(
		ctx,
		&tfprotov6.PlanResourceChangeRequest{
			TypeName:         "linux_file",
			PriorState:       readSteady.NewState,
			ProposedNewState: readSteady.NewState,
			Config:           cfgV1,
			PriorPrivate:     readSteady.Private,
		},
	)
	if err != nil {
		t.Fatalf("plan steady: %v", err)
	}

	assertNoProtoErrors(t, planSteady.Diagnostics)

	steadyAttrs := decodeFileValue(t, planSteady.PlannedState)
	assertStringAttr(t, steadyAttrs, "sha256", sha256Hex([]byte(valueV1)))
	assertNullContentAttrs(t, steadyAttrs)

	// Step 4: Increment content_wo_version = 2 with new content_wo -> updates file and sha256.
	cfgV2 := encodeFileValue(
		t,
		map[string]tftypes.Value{
			"path":                    tftypes.NewValue(tftypes.String, filePath),
			contentWOAttribute:        tftypes.NewValue(tftypes.String, valueV2),
			contentWOVersionAttribute: tftypes.NewValue(tftypes.Number, 2),
			"mode":                    tftypes.NewValue(tftypes.String, "0600"),
		},
	)

	proposedV2 := decodeFileValue(t, readSteady.NewState)
	proposedV2[contentWOVersionAttribute] = tftypes.NewValue(tftypes.Number, 2)

	planUpdate, err := server.PlanResourceChange(
		ctx,
		&tfprotov6.PlanResourceChangeRequest{
			TypeName:         "linux_file",
			PriorState:       readSteady.NewState,
			ProposedNewState: encodeFileValue(t, proposedV2),
			Config:           cfgV2,
			PriorPrivate:     readSteady.Private,
		},
	)
	if err != nil {
		t.Fatalf("plan update: %v", err)
	}

	assertNoProtoErrors(t, planUpdate.Diagnostics)

	plannedUpdateAttrs := decodeFileValue(t, planUpdate.PlannedState)
	if plannedUpdateAttrs["sha256"].IsKnown() {
		t.Fatalf(
			"planned sha256 on version bump must be unknown, got %s",
			plannedUpdateAttrs["sha256"].String(),
		)
	}

	applyUpdate, err := server.ApplyResourceChange(
		ctx,
		&tfprotov6.ApplyResourceChangeRequest{
			TypeName:       "linux_file",
			PriorState:     readSteady.NewState,
			PlannedState:   planUpdate.PlannedState,
			Config:         cfgV2,
			PlannedPrivate: planUpdate.PlannedPrivate,
		},
	)
	if err != nil {
		t.Fatalf("apply update: %v", err)
	}

	assertNoProtoErrors(t, applyUpdate.Diagnostics)

	if string(runner.files[filePath].content) != valueV2 {
		t.Fatalf("file content after update = %q, want %q", runner.files[filePath].content, valueV2)
	}

	stateV2 := decodeFileValue(t, applyUpdate.NewState)
	assertNullContentAttrs(t, stateV2)
	assertStringAttr(t, stateV2, "sha256", sha256Hex([]byte(valueV2)))

	// Step 5: External drift on disk -> Read updates sha256 without populating content, Plan marks sha256 unknown.
	runner.files[filePath].content = []byte("tampered\n")

	readDrift, err := server.ReadResource(
		ctx,
		&tfprotov6.ReadResourceRequest{
			TypeName:     "linux_file",
			CurrentState: applyUpdate.NewState,
			Private:      applyUpdate.Private,
		},
	)
	if err != nil {
		t.Fatalf("read drift: %v", err)
	}

	assertNoProtoErrors(t, readDrift.Diagnostics)

	driftState := decodeFileValue(t, readDrift.NewState)
	assertNullContentAttrs(t, driftState)
	assertStringAttr(t, driftState, "sha256", sha256Hex([]byte("tampered\n")))

	planDrift, err := server.PlanResourceChange(
		ctx,
		&tfprotov6.PlanResourceChangeRequest{
			TypeName:         "linux_file",
			PriorState:       readDrift.NewState,
			ProposedNewState: readDrift.NewState,
			Config:           cfgV2,
			PriorPrivate:     readDrift.Private,
		},
	)
	if err != nil {
		t.Fatalf("plan drift: %v", err)
	}

	assertNoProtoErrors(t, planDrift.Diagnostics)

	if decodeFileValue(t, planDrift.PlannedState)["sha256"].IsKnown() {
		t.Fatal("planned sha256 after external drift must be unknown to trigger rewrite")
	}
}

func TestFileWriteOnlyConfigValidation(t *testing.T) {
	ctx := context.Background()
	server := newTestFileServer(t, newFakeFileRunner())

	cases := []struct {
		name  string
		attrs map[string]tftypes.Value
	}{
		{
			name: "content_wo with content",
			attrs: map[string]tftypes.Value{
				"path":                    tftypes.NewValue(tftypes.String, "/etc/test.conf"),
				"content":                 tftypes.NewValue(tftypes.String, "plain"),
				contentWOAttribute:        tftypes.NewValue(tftypes.String, "secret"),
				contentWOVersionAttribute: tftypes.NewValue(tftypes.Number, 1),
			},
		},
		{
			name: "content_wo with content_base64",
			attrs: map[string]tftypes.Value{
				"path":                    tftypes.NewValue(tftypes.String, "/etc/test.conf"),
				"content_base64":          tftypes.NewValue(tftypes.String, "aGVsbG8="),
				contentWOAttribute:        tftypes.NewValue(tftypes.String, "secret"),
				contentWOVersionAttribute: tftypes.NewValue(tftypes.Number, 1),
			},
		},
		{
			name: "content_wo without content_wo_version",
			attrs: map[string]tftypes.Value{
				"path":             tftypes.NewValue(tftypes.String, "/etc/test.conf"),
				contentWOAttribute: tftypes.NewValue(tftypes.String, "secret"),
			},
		},
		{
			name: "content_wo_version without content_wo",
			attrs: map[string]tftypes.Value{
				"path":                    tftypes.NewValue(tftypes.String, "/etc/test.conf"),
				"content":                 tftypes.NewValue(tftypes.String, "plain"),
				contentWOVersionAttribute: tftypes.NewValue(tftypes.Number, 1),
			},
		},
		{
			name: "content_wo_version below 1",
			attrs: map[string]tftypes.Value{
				"path":                    tftypes.NewValue(tftypes.String, "/etc/test.conf"),
				contentWOAttribute:        tftypes.NewValue(tftypes.String, "secret"),
				contentWOVersionAttribute: tftypes.NewValue(tftypes.Number, 0),
			},
		},
	}

	for _, testCase := range cases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				resp, err := server.ValidateResourceConfig(
					ctx,
					&tfprotov6.ValidateResourceConfigRequest{
						TypeName: "linux_file",
						Config:   encodeFileValue(t, testCase.attrs),
					},
				)
				if err != nil {
					t.Fatalf("validate config: %v", err)
				}

				hasError := false

				for _, diagItem := range resp.Diagnostics {
					if diagItem.Severity == tfprotov6.DiagnosticSeverityError {
						hasError = true

						break
					}
				}

				if !hasError {
					t.Fatalf("expected validation error for %s, got none", testCase.name)
				}
			},
		)
	}
}

func TestAccFileDataSource(t *testing.T) {
	p := testPath("data.txt")
	cleanupRemoteDir(t, p)
	resource.Test(
		t,
		resource.TestCase{
			PreCheck:                 func() { testAccPreCheckLinux(t) },
			ProtoV6ProviderFactories: testAccProviders,
			Steps: []resource.TestStep{
				{
					Config: fmt.Sprintf(
						`
resource "linux_file" "source" {
  path    = %q
  content = "some data"
  mode    = "0600"
}

data "linux_file" "test" {
  path = linux_file.source.path
}
`,
						p,
					),
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckResourceAttr(
							"data.linux_file.test",
							"content",
							"some data",
						),
						resource.TestCheckResourceAttr(
							"data.linux_file.test",
							"content_base64",
							"c29tZSBkYXRh",
						),
						resource.TestCheckResourceAttr("data.linux_file.test", "mode", "0600"),
						resource.TestCheckResourceAttrPair(
							"data.linux_file.test",
							"sha256",
							"linux_file.source",
							"sha256",
						),
					),
				},
			},
		},
	)
}
