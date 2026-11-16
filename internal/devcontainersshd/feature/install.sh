#!/bin/sh
# agentloop-sshd devcontainer feature (agentloop#1516 A4), added to every
# prebuilt devcontainer image by agentloop. It makes the image ready for an
# OpenSSH server run as the devcontainer's remote user, without root:
#
#   - openssh-server (sshd, ssh-keygen; sftp is sshd's internal-sftp);
#   - the remote user's account unlocked for key login: sshd (without PAM)
#     refuses an account whose password field starts with "!", which is what
#     useradd leaves; "*" still allows no password;
#   - no "tty" group: an unprivileged sshd hands the pty to that group and
#     fails with chown(/dev/pts/N, uid, 5): Operation not permitted; without
#     it OpenSSH uses the user's own group;
#   - /usr/local/bin/agentloop-sshd, which an IDE workspace runs. Workers run
#     the same image and never start it.
set -eu

if [ ! -x /usr/sbin/sshd ] && ! command -v sshd >/dev/null 2>&1; then
	if command -v apt-get >/dev/null 2>&1; then
		export DEBIAN_FRONTEND=noninteractive
		apt-get update
		apt-get install -y --no-install-recommends openssh-server
		rm -rf /var/lib/apt/lists/*
	elif command -v apk >/dev/null 2>&1; then
		apk add --no-cache openssh-server openssh-keygen
	elif command -v dnf >/dev/null 2>&1; then
		dnf install -y openssh-server
		dnf clean all
	elif command -v microdnf >/dev/null 2>&1; then
		microdnf install -y openssh-server
		microdnf clean all
	elif command -v yum >/dev/null 2>&1; then
		yum install -y openssh-server
		yum clean all
	else
		echo "agentloop-sshd: no supported package manager (apt-get, apk, dnf, microdnf, yum)" >&2
		exit 1
	fi
fi
# Host keys a package generated would be the same in every container of the
# image; agentloop-sshd makes its own per workspace.
rm -f /etc/ssh/ssh_host_*

user="${_REMOTE_USER:-}"
if [ -n "$user" ] && [ "$user" != root ] && [ -f /etc/shadow ]; then
	awk -F: -v OFS=: -v u="$user" '$1 == u && $2 ~ /^!/ { $2 = "*" } { print }' /etc/shadow >/etc/shadow.agentloop
	cat /etc/shadow.agentloop >/etc/shadow
	rm -f /etc/shadow.agentloop
fi

for f in /etc/group /etc/gshadow; do
	if [ -f "$f" ] && grep -q '^tty:' "$f"; then
		grep -v '^tty:' "$f" >"$f.agentloop" || true
		cat "$f.agentloop" >"$f"
		rm -f "$f.agentloop"
	fi
done

install -m 0755 "$(dirname "$0")/agentloop-sshd" /usr/local/bin/agentloop-sshd
