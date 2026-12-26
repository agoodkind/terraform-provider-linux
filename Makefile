# `make help` lists every target. Build and release come from the central
# go-makefile pipeline that bootstrap.mk fetches at parse time.

BINARY := terraform-provider-linux
CMD    := .

GO_MK_MODULES := go-build.mk go-release.mk

include bootstrap.mk

.PHONY: generate testenv-up testenv-down testacc-ssh

generate:
	cd tools; go generate ./...

TESTENV_ENGINE ?= podman
TESTENV_RUN_FLAGS ?= --privileged
TESTENV_NAME = terraform-provider-linux-testenv

testenv-up:
	$(TESTENV_ENGINE) build -t $(TESTENV_NAME) -f testenv/Containerfile testenv
	$(TESTENV_ENGINE) run -d --name $(TESTENV_NAME) -p 127.0.0.1:2222:22 $(TESTENV_RUN_FLAGS) $(TESTENV_NAME)
	@for i in $$(seq 30); do \
		$(TESTENV_ENGINE) exec $(TESTENV_NAME) systemctl is-active --quiet ssh && exit 0; \
		sleep 1; \
	done; echo "sshd did not start" >&2; exit 1

testenv-down:
	$(TESTENV_ENGINE) rm -f $(TESTENV_NAME)

testacc-ssh:
	TF_ACC=1 LINUX_MODE=ssh LINUX_SSH_HOST=127.0.0.1 LINUX_SSH_PORT=2222 \
	LINUX_SSH_USER=deploy LINUX_SSH_PASSWORD=deploy LINUX_SSH_INSECURE_IGNORE_HOST_KEY=true \
	LINUX_SUDO=true LINUX_SUDO_PASSWORD=deploy LINUX_ACC_SYSTEMD=1 LINUX_ACC_ROOT=1 \
	go test -v -cover -timeout 30m ./internal/provider/
