# SPDX-License-Identifier: GPL-2.0-only

ifneq ($(KERNELRELEASE),)

obj-m := monofs.o
monofs-y := main.o fs_context.o super.o namespace.o native.o read.o sysfs.o

else

KDIR ?= /lib/modules/$(shell uname -r)/build

.PHONY: all clean help

all:
	@if [ ! -f "$(KDIR)/Makefile" ]; then \
		echo "Error: '$(KDIR)' is not a kernel build tree (no Makefile)."; \
		echo "Install matching kernel headers (for example,"; \
		echo "  apt install linux-headers-\$$(uname -r))"; \
		echo "or set KDIR=/path/to/a/configured/kernel/build."; \
		echo "Minimal header stubs shipped by some WSL/container images are not"; \
		echo "enough: they cannot build out-of-tree modules."; \
		exit 1; \
	fi
	$(MAKE) -C $(KDIR) M=$(CURDIR) modules

clean:
	@rm -rf *.o *.ko *.mod *.mod.c *.symvers modules.order Module.symvers .tmp_versions .*.cmd

help:
	@echo "Usage: make -C monofs-kmod [all|clean]"
	@echo "  all   Build the out-of-tree monofs kernel module (read-only)"
	@echo "  clean Remove generated kernel module artifacts"
	@echo ""
	@echo "Override KDIR if your kernel headers live elsewhere:"
	@echo "  make -C monofs-kmod KDIR=/path/to/kernel/build all"

endif
