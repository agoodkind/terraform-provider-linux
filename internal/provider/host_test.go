package provider

import (
	"context"
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestAccHostname(t *testing.T) {
	name := "tf-acc-" + acctest.RandString(6)
	resource.Test(
		t,
		resource.TestCase{
			PreCheck: func() {
				testAccPreCheckRoot(t)
				c := testClient(t)
				current, _, err := c.Hostname(context.Background())
				if err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { _ = c.SetHostname(context.Background(), current) })
			},
			ProtoV6ProviderFactories: testAccProviders,
			Steps: []resource.TestStep{
				{
					Config: fmt.Sprintf(
						`
resource "linux_hostname" "test" {
  name = %q
}

data "linux_host" "test" {
  depends_on = [linux_hostname.test]
}
`,
						name,
					),
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckResourceAttr("data.linux_host.test", "hostname", name),
						checkRemoteFile(t, "/etc/hostname", name+"\n", "0644"),
					),
				},
			},
		},
	)
}

func TestAccHostDataSource(t *testing.T) {
	resource.Test(
		t,
		resource.TestCase{
			PreCheck:                 func() { testAccPreCheckLinux(t) },
			ProtoV6ProviderFactories: testAccProviders,
			Steps: []resource.TestStep{
				{
					Config: `data "linux_host" "test" {}`,
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckResourceAttrSet("data.linux_host.test", "hostname"),
						resource.TestCheckResourceAttrSet("data.linux_host.test", "kernel_release"),
						resource.TestCheckResourceAttrSet("data.linux_host.test", "architecture"),
						resource.TestCheckResourceAttrSet("data.linux_host.test", "os_id"),
						resource.TestCheckResourceAttrSet(
							"data.linux_host.test",
							"package_manager",
						),
						resource.TestCheckResourceAttrWith(
							"data.linux_host.test",
							"cpu_count",
							nonZero,
						),
						resource.TestCheckResourceAttrWith(
							"data.linux_host.test",
							"memory_total",
							nonZero,
						),
					),
				},
			},
		},
	)
}

func nonZero(value string) error {
	if value == "" || value == "0" {
		return fmt.Errorf("expected a positive number, got %q", value)
	}

	return nil
}
