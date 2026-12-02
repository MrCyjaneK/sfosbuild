#!/bin/sh
# Add the host user with passwordless sudo, then exec the command as that user.
set -eu

uid=${HOST_UID:?}
gid=${HOST_GID:?}
name=${HOST_USER:-sfosbuild}
home=${HOST_HOME:-/}

case $name in
''|*[!A-Za-z0-9_.-]*|[0-9]*)
	name=sfosbuild
	;;
esac
if [ "${#name}" -gt 32 ]; then
	name=sfosbuild
fi

if ! awk -F: -v g="$gid" 'BEGIN{found=0} $3==g {found=1} END{exit !found}' /etc/group; then
	groupadd -K GID_MIN=1 -K GID_MAX=999999 -g "$gid" "sfosbuild${gid}"
fi
group=$(awk -F: -v g="$gid" '$3==g {print $1; exit}' /etc/group)

existing=$(awk -F: -v u="$uid" '$3==u {print $1; exit}' /etc/passwd 2>/dev/null || true)
if [ -n "$existing" ]; then
	name=$existing
else
	if awk -F: -v n="$name" 'BEGIN{found=0} $1==n {found=1} END{exit !found}' /etc/passwd; then
		name="sfosbuild${uid}"
	fi
	if awk -F: -v n="$name" 'BEGIN{found=0} $1==n {found=1} END{exit !found}' /etc/passwd; then
		echo "sfosbuild: account name ${name} already exists" >&2
		exit 1
	fi
	useradd -K UID_MIN=1 -K UID_MAX=999999 -M -N -u "$uid" -g "$gid" -d "$home" -s /bin/sh "$name"
fi

if [ ! -f /etc/sudoers ]; then
	printf '%s\n' 'Defaults !requiretty' '#includedir /etc/sudoers.d' > /etc/sudoers
	chmod 440 /etc/sudoers
elif ! grep -q 'includedir /etc/sudoers.d' /etc/sudoers; then
	echo '#includedir /etc/sudoers.d' >> /etc/sudoers
fi
mkdir -p /etc/sudoers.d
printf 'Defaults:%s !requiretty\n%s ALL=(ALL) NOPASSWD: ALL\n' "$name" "$name" > /etc/sudoers.d/sfosbuild
chmod 440 /etc/sudoers.d/sfosbuild

own_dir() {
	d=$1
	dev=$2
	chown "$uid:$gid" "$d"
	for child in "$d"/* "$d"/.[!.]* "$d"/..?*; do
		[ -e "$child" ] || continue
		if [ ! -d "$child" ]; then
			chown "$uid:$gid" "$child"
			continue
		fi
		[ "$(stat -c %d "$child")" = "$dev" ] || continue
		own_dir "$child" "$dev"
	done
}
if [ -n "$home" ] && [ "$home" != / ]; then
	mkdir -p "$home"
	own_dir "$home" "$(stat -c %d "$home")"
fi

export HOME="$home"
export USER="$name"
export LOGNAME="$name"

if [ "$#" -eq 0 ]; then
	set -- sh -i
fi

if command -v runuser >/dev/null 2>&1; then
	exec runuser -u "$name" -g "$group" --preserve-environment -- "$@"
fi
if command -v sudo >/dev/null 2>&1; then
	exec sudo --preserve-env -u "$name" -g "$group" -- "$@"
fi
echo "sfosbuild: need runuser or sudo to run as ${name}" >&2
exit 1
