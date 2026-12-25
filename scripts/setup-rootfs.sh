#!/usr/bin/env bash
# Build the layers directory the container runs on, from a static busybox.
#
# usage: setup-rootfs.sh [layers-dir]      (default: ./layers)
#   BUSYBOX=/path/to/busybox   use this binary instead of the one in PATH
#
# Safe to run again: it refreshes busybox and its links in lower/ and never
# touches what containers wrote to upper/.
set -euo pipefail

die() {
	echo "setup-rootfs: $*" >&2
	exit 1
}

[ $# -le 1 ] || die "usage: setup-rootfs.sh [layers-dir]"
layers=${1:-./layers}
[ -n "$layers" ] || die "the layers directory must not be empty"

busybox=${BUSYBOX:-$(command -v busybox || true)}
[ -n "$busybox" ] || die "busybox not found. Install it (Debian/Ubuntu: sudo apt install busybox-static) or set BUSYBOX=/path/to/busybox"
if [ ! -f "$busybox" ] || [ ! -x "$busybox" ]; then
	die "$busybox is not an executable file"
fi

# After pivot_root the host's libraries are out of reach, so a dynamic busybox
# would fail with a confusing "no such file or directory": the missing file is
# its loader, not busybox itself.
[ "$(head -c 4 "$busybox" | tr -d '\0')" = $'\x7fELF' ] || die "$busybox is not an ELF binary"
command -v ldd >/dev/null || die "ldd is needed to check that busybox is static"
if (LC_ALL=C ldd "$busybox" 2>&1 || true) | grep -E '=>|/ld' >/dev/null; then
	die "$busybox is dynamically linked and cannot run inside the container. Install busybox-static or set BUSYBOX to a static build"
fi

lower=$layers/lower
mkdir -p "$lower"/{bin,proc,dev,tmp,etc,root} "$layers"/{upper,work,merged}
chmod 1777 "$lower/tmp"
chmod 700 "$lower/root"

if ! [ "$busybox" -ef "$lower/bin/busybox" ]; then
	install -m 755 "$busybox" "$lower/bin/busybox"
fi

wanted=(
	sh ls cat echo printf pwd env id whoami hostname uname date
	cp mv rm ln mkdir rmdir touch chmod chown stat readlink find du df dd mknod
	head tail grep sed awk cut sort uniq tr wc tee xargs seq less vi clear
	true false test '[' expr which sleep yes time timeout
	ps top free kill killall pgrep pkill pstree nproc
	mount umount ip ifconfig route ping nc wget
)

# busybox builds differ in which applets they contain. A link to a missing one
# would only produce "applet not found", so link what this build really has.
available=$("$busybox" --list 2>/dev/null || true)
linked=0
for applet in "${wanted[@]}"; do
	if [ -n "$available" ] && ! grep -Fxq -- "$applet" <<<"$available"; then
		continue
	fi
	link=$lower/bin/$applet
	# A real file here was put there on purpose. Leave it alone.
	if [ -e "$link" ] && [ ! -L "$link" ]; then
		continue
	fi
	ln -sfn busybox "$link"
	linked=$((linked + 1))
done
[ -e "$lower/bin/sh" ] || die "$busybox has no sh applet, so the container would have no shell"

# Just enough for id, whoami and ls -l to print names instead of numbers.
[ -e "$lower/etc/passwd" ] || cat >"$lower/etc/passwd" <<'PASSWD'
root:x:0:0:root:/root:/bin/sh
nobody:x:65534:65534:nobody:/:/bin/false
PASSWD
[ -e "$lower/etc/group" ] || cat >"$lower/etc/group" <<'GROUP'
root:x:0:
nogroup:x:65534:
GROUP

echo "$layers is ready: $linked applets linked to $busybox"
