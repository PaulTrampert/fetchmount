# Static binaries: modernc SQLite and go-fuse are pure Go.
export CGO_ENABLED = 0
GO ?= go
BIN := bin

PREFIX ?= /usr/local
SYSCONFDIR ?= /etc
DESTDIR ?=

.PHONY: deps build test test-fuse test-tray test-fm test-install e2e-tools vet e2e clean tarball rpm \
	deb install install-cli install-tray install-nautilus install-nemo install-caja install-dolphin \
	uninstall uninstall-cli uninstall-tray uninstall-nautilus uninstall-nemo uninstall-caja uninstall-dolphin \
	arch-repo

# Stripped: every rclone backend is linked in, and the symbol tables
# would add 35 MB to each binary (panics still name functions).
GO_LDFLAGS ?= -s -w
# The version the binaries say they are (`--version`): git describe here,
# the version job's output in CI (.github/workflows/ci.yml). Packages and
# tarballs are named after it too. It is added to GO_LDFLAGS rather than
# being part of it, so a packager's GO_LDFLAGS (the rpm spec's) keeps it.
# Without git (an unpacked source tarball) and without VERSION set, the
# binaries say dev.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null)
# The commit they were built from, which a release's VERSION doesn't name
# (fetchmount components, #96). Packaging that builds from a source
# tarball passes it the way it passes VERSION.
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null)
VERSION_LDFLAGS = $(if $(VERSION),-X github.com/PaulTrampert/fetchmount/internal/version.Version=$(VERSION)) \
	$(if $(COMMIT),-X github.com/PaulTrampert/fetchmount/internal/version.Commit=$(COMMIT))
# The tray, the GTK extensions and the Dolphin plugins carry the same
# version and commit, written in as they are installed, so that
# `fetchmount components` can tell which build each one is. Python
# components get them as VERSION and COMMIT lines (dev and empty in the
# sources); the Dolphin plugins as a string in the binary.
STAMP_VERSION = $(or $(VERSION),dev)
stamp_py = -e 's|^VERSION = .*|VERSION = "$(STAMP_VERSION)"|' -e 's|^COMMIT = .*|COMMIT = "$(COMMIT)"|'

# Installs the distribution's packages that TARGETS need, and Go
# (scripts/install-deps.sh, scripts/deps.txt); by default, what build, test,
# test-tray and test-fm need. It asks before running sudo.
TARGETS ?=
deps:
	scripts/install-deps.sh $(TARGETS)

build:
	$(GO) build -trimpath -ldflags='$(GO_LDFLAGS) $(VERSION_LDFLAGS)' -o $(BIN)/ ./cmd/...

vet:
	$(GO) vet ./...
	$(GO) vet -tags fuse ./...

# Unit tests: no FUSE mounts, no network. Safe on a developer machine.
test:
	$(GO) test ./...

# Compile the FUSE mount tests to a binary for the e2e VM.
test-fuse:
	$(GO) test -tags fuse -c -o $(BIN)/fuse.test ./internal/frontend/fuse

# Tools the tests need: a stand-in notification server (e2e VMs) and a
# stand-in daemon (tray tests).
e2e-tools:
	$(GO) build -trimpath -o $(BIN)/ ./test/e2e/fakenotifyd ./test/e2e/davserver ./test/desktop/fakedaemon

# The tray's tests, headless, on a private session bus (needs PySide6 and
# dbus-python).
test-tray: e2e-tools
	desktop/tray/run_tests.sh

# The file manager extensions' core (Nautilus, Nemo, Caja), against the
# stand-in daemon on a private session bus (needs PyGObject).
test-fm: e2e-tools
	desktop/gtkfm/run_tests.sh

# End-to-end test in VMs (test/e2e/README.md).
# Every protocol in turn (M4: the suite passes on more than one backend).
E2E_PROTOCOLS ?= sftp webdav
e2e: build test-fuse e2e-tools
	for p in $(E2E_PROTOCOLS); do test/e2e/run.sh $$p || exit 1; done

clean:
	rm -rf $(BIN) $(DIST) desktop/dolphin/build

# Installs what `make build` built, split the way the packages are (#26):
#   install-cli       daemon, CLI, systemd user unit, icons, link MIME type
#   install-tray      tray and app, launchers, autostart, D-Bus activation,
#                     and fetchmount_fm.py, which the GTK extensions share
#   install-nautilus, install-nemo, install-caja   one extension shim each
#   install-dolphin   the Dolphin plugins (built here, against KF6)
# `install` is all of them but Dolphin (PLAN.md §12). Packagers:
#   make build && make install-cli PREFIX=/usr DESTDIR=$$pkgdir
FM_EXTENSIONS := nautilus nemo caja

install: install-cli install-tray $(addprefix install-,$(FM_EXTENSIONS))

# Into a package's tree (DESTDIR set), the caches are the package
# manager's job.
define refresh_caches
	if [ -z "$(DESTDIR)" ]; then gtk-update-icon-cache -q -t $(PREFIX)/share/icons/hicolor 2>/dev/null || true; fi
	if [ -z "$(DESTDIR)" ]; then update-mime-database $(PREFIX)/share/mime 2>/dev/null || true; fi
	if [ -z "$(DESTDIR)" ]; then update-desktop-database -q $(PREFIX)/share/applications 2>/dev/null || true; fi
endef

install-cli:
	install -Dm755 $(BIN)/fetchmountd $(DESTDIR)$(PREFIX)/bin/fetchmountd
	install -Dm755 $(BIN)/fetchmount $(DESTDIR)$(PREFIX)/bin/fetchmount
	install -dm755 $(DESTDIR)$(PREFIX)/lib/systemd/user
	sed 's|/usr/bin/fetchmountd|$(PREFIX)/bin/fetchmountd|' packaging/systemd/fetchmountd@.service \
		> $(DESTDIR)$(PREFIX)/lib/systemd/user/fetchmountd@.service
	for d in apps emblems status; do \
		install -Dm644 -t $(DESTDIR)$(PREFIX)/share/icons/hicolor/scalable/$$d desktop/icons/hicolor/scalable/$$d/*.svg; \
	done
	install -Dm644 desktop/links/fetchmount-links.xml $(DESTDIR)$(PREFIX)/share/mime/packages/fetchmount-links.xml
	install -dm755 $(DESTDIR)$(PREFIX)/share/applications
	sed 's|^Exec=fetchmount |Exec=$(PREFIX)/bin/fetchmount |' desktop/links/fetchmount-open-link.desktop \
		> $(DESTDIR)$(PREFIX)/share/applications/fetchmount-open-link.desktop
	$(refresh_caches)

install-tray:
	install -Dm644 -t $(DESTDIR)$(PREFIX)/share/fetchmount/tray/fetchmount_tray desktop/tray/fetchmount_tray/*.py
	sed $(stamp_py) desktop/tray/fetchmount_tray/__init__.py \
		> $(DESTDIR)$(PREFIX)/share/fetchmount/tray/fetchmount_tray/__init__.py
	# The About window's hero, next to the module that shows it.
	install -Dm644 -t $(DESTDIR)$(PREFIX)/share/fetchmount/tray/fetchmount_tray desktop/icons/fetchmount-hero-stacked.svg
	install -dm755 $(DESTDIR)$(PREFIX)/bin
	sed 's|/usr/share/fetchmount/tray|$(PREFIX)/share/fetchmount/tray|' desktop/tray/fetchmount-tray \
		> $(DESTDIR)$(PREFIX)/bin/fetchmount-tray
	chmod 755 $(DESTDIR)$(PREFIX)/bin/fetchmount-tray
	install -Dm644 desktop/tray/org.fetchmount.Tray.desktop $(DESTDIR)$(PREFIX)/share/applications/org.fetchmount.Tray.desktop
	install -Dm644 desktop/tray/fetchmount-tray-autostart.desktop $(DESTDIR)$(SYSCONFDIR)/xdg/autostart/org.fetchmount.Tray.desktop
	install -dm755 $(DESTDIR)$(PREFIX)/share/dbus-1/services
	sed 's|/usr/bin/fetchmount-tray|$(PREFIX)/bin/fetchmount-tray|' desktop/tray/org.fetchmount.Tray.service \
		> $(DESTDIR)$(PREFIX)/share/dbus-1/services/org.fetchmount.Tray.service
	install -Dm644 -t $(DESTDIR)$(PREFIX)/share/fetchmount/fm desktop/gtkfm/fetchmount_fm.py
	$(refresh_caches)

$(addprefix install-,$(FM_EXTENSIONS)): install-%:
	install -dm755 $(DESTDIR)$(PREFIX)/share/$*-python/extensions
	sed -e 's|/usr/share/fetchmount/fm|$(PREFIX)/share/fetchmount/fm|' $(stamp_py) desktop/gtkfm/$*/fetchmount.py \
		> $(DESTDIR)$(PREFIX)/share/$*-python/extensions/fetchmount.py

# Removes what the install targets above put in place, split the same way,
# for the same PREFIX, SYSCONFDIR and DESTDIR. User data stays: the
# profiles' config and state, their local folders and enabled units.
# Directories are removed only when they are fetchmount's own
# (share/fetchmount); shared ones like bin or share/applications stay.
# test/install/uninstall.sh checks that these lists match what install
# puts in place.
ICONS := $(patsubst desktop/icons/%,$(PREFIX)/share/icons/%,$(wildcard desktop/icons/hicolor/scalable/*/*.svg))
CLI_FILES := $(PREFIX)/bin/fetchmountd $(PREFIX)/bin/fetchmount \
	$(PREFIX)/lib/systemd/user/fetchmountd@.service $(ICONS) \
	$(PREFIX)/share/mime/packages/fetchmount-links.xml \
	$(PREFIX)/share/applications/fetchmount-open-link.desktop
TRAY_FILES := $(PREFIX)/bin/fetchmount-tray \
	$(PREFIX)/share/applications/org.fetchmount.Tray.desktop \
	$(SYSCONFDIR)/xdg/autostart/org.fetchmount.Tray.desktop \
	$(PREFIX)/share/dbus-1/services/org.fetchmount.Tray.service
# Removed whole: Python may have left bytecode next to the modules.
TRAY_DIRS := $(PREFIX)/share/fetchmount/tray $(PREFIX)/share/fetchmount/fm

uninstall: uninstall-cli uninstall-tray $(addprefix uninstall-,$(FM_EXTENSIONS))

uninstall-cli:
	rm -f $(addprefix $(DESTDIR),$(CLI_FILES))
	$(refresh_caches)

uninstall-tray:
	rm -f $(addprefix $(DESTDIR),$(TRAY_FILES))
	rm -rf $(addprefix $(DESTDIR),$(TRAY_DIRS))
	if [ -d $(DESTDIR)$(PREFIX)/share/fetchmount ]; then rmdir --ignore-fail-on-non-empty $(DESTDIR)$(PREFIX)/share/fetchmount; fi
	$(refresh_caches)

$(addprefix uninstall-,$(FM_EXTENSIONS)): uninstall-%:
	rm -f $(DESTDIR)$(PREFIX)/share/$*-python/extensions/fetchmount.py

# Checks that the per-package targets together install exactly what
# `install` does, with no file in two packages, and that the uninstall
# targets remove it all again, and that what they install says which build
# it is (fetchmount components reads it back). No root needed.
test-install: build
	test/install/split.sh
	test/install/uninstall.sh
	test/install/stamp.sh

# The Dolphin plugins (KF6; needs extra-cmake-modules and the KIO headers).
install-dolphin:
	cmake -S desktop/dolphin -B desktop/dolphin/build -DCMAKE_INSTALL_PREFIX=$(PREFIX) -DCMAKE_BUILD_TYPE=Release \
		-DFETCHMOUNT_VERSION='$(STAMP_VERSION)' -DFETCHMOUNT_COMMIT='$(COMMIT)'
	cmake --build desktop/dolphin/build
	DESTDIR=$(DESTDIR) cmake --install desktop/dolphin/build

# The plugins go to Qt's plugin directory, which only CMake knows, so this
# removes what the last install-dolphin listed in its manifest (paths
# without DESTDIR). `make clean` deletes the manifest; without it, run
# install-dolphin again, which rewrites it, then this.
DOLPHIN_MANIFEST := desktop/dolphin/build/install_manifest.txt
uninstall-dolphin:
	@[ -f $(DOLPHIN_MANIFEST) ] || { echo "$(DOLPHIN_MANIFEST) is missing: run make install-dolphin (same PREFIX and DESTDIR) to recreate it, then make uninstall-dolphin"; exit 1; }
	sed '/^\//!d; s|^|$(DESTDIR)|' $(DOLPHIN_MANIFEST) | xargs -r -d '\n' rm -f

# A binary tarball: the `make install` tree for PREFIX=/usr, to be unpacked
# over / (packaging/tarball/INSTALL). The Dolphin plugins aren't in it:
# they link against the distribution's KF6. Only files are archived, no
# directories, so unpacking never changes the mode of /usr or /etc.
#   make tarball [TARBALL_ARCH=arm64] [VERSION=0.0.1]
DIST := dist
TARBALL_ARCH ?= $(shell $(GO) env GOARCH)
TARBALL := fetchmount-$(VERSION)-linux-$(TARBALL_ARCH)
tarball:
	rm -rf $(DIST)/$(TARBALL) $(DIST)/$(TARBALL).tar.gz
	GOOS=linux GOARCH=$(TARBALL_ARCH) $(GO) build -trimpath -ldflags='$(GO_LDFLAGS) $(VERSION_LDFLAGS)' -o $(DIST)/$(TARBALL)/bin/ ./cmd/...
	$(MAKE) install BIN=$(DIST)/$(TARBALL)/bin DESTDIR=$(CURDIR)/$(DIST)/$(TARBALL)/root PREFIX=/usr SYSCONFDIR=/etc
	install -Dm644 -t $(DIST)/$(TARBALL)/root/usr/share/doc/fetchmount packaging/tarball/INSTALL LICENSE README.md
	cd $(DIST)/$(TARBALL)/root && find . ! -type d | sed 's|^\./||' | LC_ALL=C sort > ../files
	tar -C $(DIST)/$(TARBALL)/root --owner=0 --group=0 --numeric-owner --no-recursion \
		-T $(DIST)/$(TARBALL)/files -czf $(DIST)/$(TARBALL).tar.gz
	rm -rf $(DIST)/$(TARBALL)

# deb packages for the Debian or Ubuntu release this runs on (#27):
# packaging/deb/build.sh, into dist/deb. VERSION becomes the Debian version
# there (0.0.2-branch-3 becomes 0.0.2~branch.3), plus the release
# (+deb13, +ubuntu26.04).
deb: build
	VERSION='$(VERSION)' BIN='$(BIN)' packaging/deb/build.sh

# The Arch packages and a pacman repository of them, in dist/arch/repo
# (packaging/arch/build.sh). On Arch, as a user other than root. VERSION
# maps to pkgver as packaging/arch/pkgver.sh describes.
arch-repo:
	packaging/arch/build.sh '$(VERSION)'

# The rpms (#28), on Fedora: every package of the split, Dolphin plugins
# included, into dist/rpm/. VERSION is mapped to an rpm Version by
# packaging/rpm/version.sh (0.0.2-branch-3 becomes 0.0.2~branch.3).
rpm:
	packaging/rpm/build.sh '$(VERSION)'
