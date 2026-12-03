# SPDX-FileCopyrightText: The RamenDR authors
# SPDX-License-Identifier: Apache-2.0

REGISTRY ?= quay.io
REPOSITORY ?= nirsof
NAME ?= cirros
VERSION ?= 0.6.3
RELEASE ?= 1

work := work.qcow2
disk := cirros-$(VERSION)-$(RELEASE).qcow2
container := $(REGISTRY)/$(REPOSITORY)/$(NAME):$(VERSION)-$(RELEASE)

# Look in Rocky's /usr/libexec last. Add the colon only if PATH is nonempty:
# a leading colon would search the current directory first.
qemu_path = $${PATH:+$$PATH:}/usr/libexec

all: $(disk)
	podman build --tag $(container) --build-arg disk=$(disk) .

push:
	podman push $(container)

$(disk):
	./download-cirros --cirros-version $(VERSION) --output $(work)
	virt-customize --add $(work) \
		--copy-in ../ramen:/tmp \
		--run-command "/tmp/ramen/install" \
		--run-command "sed -i 's/^\(kernel .*\)$$/\1 quiet/' /boot/grub/menu.lst" \
		--delete "/tmp/ramen"
	qemu-img convert -f qcow2 -O qcow2 -c $(work) $@

vm: $(disk) nocloud.iso
	# Create a test overlay image top of the cirros disk.
	test -f test.qcow2 || qemu-img create -f qcow2 -b $(disk) -F qcow2 test.qcow2
	# Start a vm using the disk and nocloud.iso to avoid metadata server lookup.
	PATH="$(qemu_path)" qemu-kvm -m 256 \
		-net nic \
		-net user \
		-drive file=test.qcow2,format=qcow2,if=virtio \
		-drive file=nocloud.iso,format=raw,if=virtio

nocloud.iso: user-data meta-data
	xorrisofs -volid cidata -joliet -rational-rock -output $@ $^

clean:
	podman image rm -f $(container)
	rm -f $(disk)
	rm -f $(work)
	rm -f nocloud.iso
	rm -f test.qcow2
