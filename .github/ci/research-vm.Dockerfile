FROM ubuntu:noble-20261214 AS kernel
RUN apt-get update && apt-get install -y --no-install-recommends \
        bc binutils bison ca-certificates curl flex gcc gnupg libelf-dev libssl-dev make xz-utils \
    && rm -rf /var/lib/apt/lists/*

# Stable-release signing key pinned to the fingerprint at kernel.org/signature.html.
WORKDIR /kernel
RUN set -eu; \
    version=7.3.8; \
    fingerprint=647F28654894E3BD457199BE38DBBDC86092693E; \
    export GNUPGHOME="$(mktemp -d)"; \
    gpg --batch --auto-key-locate clear,wkd --locate-keys gregkh@kernel.org; \
    gpg --batch --export "$fingerprint" > signer.gpg; \
    test -s signer.gpg; \
    base="https://cdn.kernel.org/pub/linux/kernel/v7.x/linux-$version.tar"; \
    curl --fail --silent --show-error --retry 3 "$base.xz" -o linux.tar.xz; \
    curl --fail --silent --show-error --retry 3 "$base.sign" -o linux.tar.sign; \
    unxz linux.tar.xz; \
    gpgv --keyring /kernel/signer.gpg linux.tar.sign linux.tar; \
    tar -xf linux.tar --strip-components=1; \
    rm linux.tar linux.tar.sign signer.gpg; \
    rm -rf "$GNUPGHOME"

RUN set -eu; \
    make x86_64_defconfig; \
    scripts/config --disable MODULES --disable SOUND --disable DRM --disable WLAN \
        --disable WIRELESS --disable USB_SUPPORT --disable NETDEVICES \
        --enable SECURITY --enable SECURITY_LANDLOCK --enable SECCOMP --enable SECCOMP_FILTER \
        --enable PCI --enable VIRTIO_MENU --enable VIRTIO_PCI --enable VIRTIO_BLK \
        --enable EXT4_FS --enable DEVTMPFS --enable DEVTMPFS_MOUNT \
        --enable PROC_CHILDREN --enable TMPFS \
        --enable SERIAL_8250 --enable SERIAL_8250_CONSOLE --enable DEVPORT \
        --enable UNIX --enable INET --enable KVM_GUEST; \
    make olddefconfig; \
    for symbol in SECURITY_LANDLOCK SECCOMP_FILTER VIRTIO_PCI VIRTIO_BLK EXT4_FS \
        DEVTMPFS_MOUNT PROC_CHILDREN TMPFS SERIAL_8250_CONSOLE DEVPORT UNIX INET; do \
        grep -qx "CONFIG_${symbol}=y" .config; \
    done; \
    make -j"$(nproc)" bzImage

FROM ubuntu:noble-20261214 AS guest
RUN apt-get update && apt-get install -y --no-install-recommends \
        gcc git iproute2 libc6-dev python3 util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 2000 --user-group --home-dir /work/home artel-ci \
    && install -d -o artel-ci -g artel-ci -m 0700 /work/home /work/cache /work/tmp
COPY --chmod=0755 research-vm-guest /ci-init
COPY go/ /usr/local/go/
COPY --chown=2000:2000 modules/ /work/modules/
ADD source.tar /work/source/

FROM ubuntu:noble-20261214
RUN apt-get update && apt-get install -y --no-install-recommends \
        e2fsprogs qemu-system-x86 qemu-utils seabios \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /vm
COPY --from=kernel /kernel/arch/x86/boot/bzImage /vm/bzImage
RUN --network=none --mount=type=bind,from=guest,target=/guest \
    truncate -s 8G /tmp/guest.raw \
    && mkfs.ext4 -q -d /guest /tmp/guest.raw \
    && qemu-img convert -f raw -O qcow2 /tmp/guest.raw /vm/root.qcow2 \
    && rm /tmp/guest.raw
