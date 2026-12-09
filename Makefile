CC = ccache clang
JOBS ?= 16

LINUX_SRC ?= kernel/linux
FREEBSD_SRC ?= kernel/freebsd
FREEBSD_CONFIG ?= config/freebsd/freebsd.config
FREEBSD_IMAGE ?= image/freebsd/freebsd.qcow2
FREEBSD_DEV_IMAGE ?= $(if $(wildcard image/freebsd/dev.qcow2),image/freebsd/dev.qcow2,$(FREEBSD_IMAGE))
FREEBSD_SSHKEY ?= image/freebsd/freebsd.id_rsa
FREEBSD_OVERLAY ?=
OPENBSD_SRC ?= kernel/openbsd
OPENBSD_CONFIG ?= config/openbsd/openbsd.config
OPENBSD_IMAGE ?= image/openbsd/openbsd.qcow2
OPENBSD_DEV_IMAGE ?= $(if $(wildcard image/openbsd/dev.qcow2),image/openbsd/dev.qcow2,$(OPENBSD_IMAGE))
OPENBSD_SSHKEY ?= image/openbsd/openbsd.id_rsa
OPENBSD_OVERLAY ?=
NETBSD_SRC ?= kernel/netbsd
NETBSD_CONFIG ?= config/netbsd/netbsd.config
NETBSD_ARCH ?= amd64
NETBSD_IMAGE ?= image/netbsd/netbsd.qcow2
NETBSD_SSHKEY ?= image/netbsd/netbsd.id_rsa
NETBSD_OVERLAY ?=
NETBSD_TOOLDIR ?=
NETBSD_OBJDIR ?=
NETBSD_DESTDIR ?=
ASTERINAS_SRC ?= kernel/asterinas
ASTERINAS_CONFIG ?= config/asterinas/asterinas.toml
ASTERINAS_IMAGE ?= image/asterinas/asterinas.img
ASTERINAS_SSHKEY ?= image/asterinas/asterinas.id_rsa
ASTERINAS_OVERLAY ?=
RUXOS_SRC ?= kernel/ruxos
RUXOS_CONFIG ?= config/ruxos/ruxos.toml
RUXOS_ARCH ?= x86_64
RUXOS_SYZ_ARCH = $(if $(filter x86_64,$(RUXOS_ARCH)),amd64,$(if $(filter aarch64,$(RUXOS_ARCH)),arm64,$(RUXOS_ARCH)))
RUXOS_HAS_EXECUTOR = $(and $(filter amd64 riscv64,$(RUXOS_SYZ_ARCH)),$(shell grep -s '^executor_ruxos:' syzkaller/Makefile))

.PHONY: syzutils syzutils-linux syzutils-freebsd syzutils-openbsd syzutils-netbsd syzutils-asterinas syzutils-ruxos linux freebsd freebsd-install openbsd openbsd-install netbsd netbsd-install asterinas asterinas-install ruxos cleanrepro

syzutils: syzutils-linux

syzutils-linux:
	$(MAKE) -C syzkaller generate execprog executor symbolize crush -j8

syzutils-asterinas:
	$(MAKE) -C syzkaller generate execprog executor crush -j8

syzutils-ruxos:
	$(MAKE) -C syzkaller generate execprog prog2c symbolize crush -j8
ifneq ($(RUXOS_HAS_EXECUTOR),)
	$(MAKE) -C syzkaller TARGETOS=linux TARGETARCH=$(RUXOS_SYZ_ARCH) executor_ruxos
endif

syzutils-freebsd:
	$(MAKE) -C syzkaller generate symbolize crush -j8
	python3 scripts/freebsd/build-binary.py \
		-i $(FREEBSD_DEV_IMAGE) \
		-k $(FREEBSD_SSHKEY) \
		--syzkaller syzkaller \
		-j $(JOBS)

syzutils-openbsd:
	$(MAKE) -C syzkaller generate prog2c symbolize crush -j8
	python3 scripts/openbsd/build-binary.py \
		-i $(OPENBSD_DEV_IMAGE) \
		-k $(OPENBSD_SSHKEY) \
		--syzkaller syzkaller \
		-j $(JOBS)

syzutils-netbsd:
	$(MAKE) -C syzkaller generate prog2c symbolize crush -j8
	python3 scripts/netbsd/build-binary.py \
		-s $(NETBSD_SRC) \
		-a $(NETBSD_ARCH) \
		$(if $(NETBSD_TOOLDIR),-T $(NETBSD_TOOLDIR)) \
		$(if $(NETBSD_DESTDIR),-D $(NETBSD_DESTDIR)) \
		--syzkaller syzkaller \
		-j $(JOBS)

linux:
	$(MAKE) -C $(LINUX_SRC) CC="$(CC)" olddefconfig all -j$(JOBS)

freebsd:
	bash scripts/freebsd/build.sh \
		-s $(FREEBSD_SRC) \
		-c $(FREEBSD_CONFIG) \
		-j $(JOBS)

freebsd-install:
	python3 scripts/freebsd/install-kernel.py \
		-i $(FREEBSD_IMAGE) \
		-k $(FREEBSD_SSHKEY) \
		-d $(FREEBSD_SRC)/build/dist \
		$(if $(FREEBSD_OVERLAY),-o $(FREEBSD_OVERLAY))

openbsd:
	bash scripts/openbsd/build.sh \
		-s $(OPENBSD_SRC) \
		-c $(OPENBSD_CONFIG) \
		-i $(OPENBSD_DEV_IMAGE) \
		--key $(OPENBSD_SSHKEY) \
		-j $(JOBS)

openbsd-install:
	python3 scripts/openbsd/install-kernel.py \
		-i $(OPENBSD_IMAGE) \
		-k $(OPENBSD_SSHKEY) \
		-d $(OPENBSD_SRC)/obj \
		$(if $(OPENBSD_OVERLAY),-o $(OPENBSD_OVERLAY))

netbsd:
	bash scripts/netbsd/build.sh \
		-s $(NETBSD_SRC) \
		-c $(NETBSD_CONFIG) \
		-a $(NETBSD_ARCH) \
		$(if $(NETBSD_TOOLDIR),-T $(NETBSD_TOOLDIR)) \
		$(if $(NETBSD_OBJDIR),-O $(NETBSD_OBJDIR)) \
		$(if $(NETBSD_DESTDIR),-D $(NETBSD_DESTDIR)) \
		-j $(JOBS)

netbsd-install:
	python3 scripts/netbsd/install-kernel.py \
		-i $(NETBSD_IMAGE) \
		-k $(NETBSD_SSHKEY) \
		-a $(NETBSD_ARCH) \
		-d $(if $(NETBSD_OBJDIR),$(NETBSD_OBJDIR),$(NETBSD_SRC)/build/obj) \
		$(if $(NETBSD_OVERLAY),-o $(NETBSD_OVERLAY))

asterinas:
	bash scripts/asterinas/build.sh \
		-s $(ASTERINAS_SRC) \
		-c $(ASTERINAS_CONFIG) \
		-j $(JOBS)

asterinas-install:
	bash scripts/asterinas/install-kernel.sh \
		-i $(ASTERINAS_IMAGE) \
		-k $(ASTERINAS_SRC) \
		$(if $(ASTERINAS_OVERLAY),-o $(ASTERINAS_OVERLAY))

ruxos:
	bash scripts/ruxos/build.sh \
		-s $(RUXOS_SRC) \
		-c $(RUXOS_CONFIG) \
		--arch $(RUXOS_ARCH) \
		-j $(JOBS)

cleanrepro:
	find repro/ -type f ! -name '.gitkeep' ! -name '*.cfg' -delete
