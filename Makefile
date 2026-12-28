.PHONY: install uninstall test check dist
ENT = hack/vz.entitlements
# The oldest macOS the README supports. Without it cgo targets the macOS of the build machine, and
# the binary does not start on an older one. As flags, not MACOSX_DEPLOYMENT_TARGET: go build does not
# see that variable change and would reuse cached objects of the other target.
MINOS = -mmacosx-version-min=13.0
export CGO_CFLAGS = -O2 -g $(MINOS)
export CGO_LDFLAGS = -O2 -g $(MINOS)

bin/kubesilicond: go.mod go.sum $(shell find cmd/kubesilicond internal -name '*.go')
	go build -o $@ ./cmd/kubesilicond
	codesign --force --sign - --entitlements $(ENT) $@ 2>/dev/null || codesign --force --sign - --entitlements $(ENT) $@

test:
	go test ./...

# make check: what CI runs, before every commit. Tracked and new Go files only, so the agent
# worktrees under .claude/ are not formatted.
GOFMT = gofmt -l $(shell git ls-files -co --exclude-standard '*.go')

check:
	@test -z "$$($(GOFMT))" || { $(GOFMT); exit 1; }
	go vet ./...
	go test -race ./...

bin/kubesilicon: go.mod go.sum $(shell find cmd/kubesilicon -name '*.go')
	go build -o $@ ./cmd/kubesilicon

# make dist TAG=v1.2.3: what a release carries, in bin/dist. The signature is ad hoc: it has the
# entitlement Virtualization.framework asks for but is not notarized, so Gatekeeper blocks a copy
# downloaded with a browser; curl and Homebrew do not quarantine theirs.
DIST = bin/dist
TARBALL = kubesilicon-$(TAG)-darwin-arm64.tar.gz
dist: bin/kubesilicond bin/kubesilicon
	@test -n "$(TAG)" || { echo "usage: make dist TAG=<vX.Y.Z>"; exit 2; }
	mkdir -p $(DIST)
	tar -czf $(DIST)/$(TARBALL) LICENSE -C bin kubesilicond kubesilicon
	for f in config/crd/*.yaml; do echo ---; cat $$f; done >$(DIST)/crds.yaml
	cp config/rbac/daemon.yaml $(DIST)/rbac.yaml
	cd $(DIST) && shasum -a 256 $(TARBALL) crds.yaml rbac.yaml >checksums.txt
	hack/formula.sh $(TAG) $$(shasum -a 256 $(DIST)/$(TARBALL) | cut -d' ' -f1) >$(DIST)/kubesilicon.rb

# make install CTX=kind-kubesilicon [KCFG=kubeconfig]: build, install the CRD, run the daemon at login
install:
	@test -n "$(CTX)" || { echo "usage: make install CTX=<kube-context>"; exit 2; }
	@echo "1/3 building the daemon and the client"
	@$(MAKE) -s bin/kubesilicond bin/kubesilicon
	@echo "2/3 adding the SiliconVM and SiliconJob types to the cluster $(CTX)"
	@if [ -n "$(KCFG)" ]; then echo "(skipped: KCFG is set, hack/daemon-kubeconfig.sh applied them)"; else kubectl --context $(CTX) apply -f config/crd/; fi
	@echo "3/3 starting the daemon in the background"
	@hack/agent.sh install $(CTX) $(KCFG)

uninstall:
	@hack/agent.sh uninstall
