#!/bin/sh
# agentloop-sshd devcontainer feature (agentloop#1516 A4), added to every
# prebuilt devcontainer image by agentloop. Workers and IDE workspaces run the
# same image; only a workspace starts sshd.
#
# At build time (here, as root) it installs openssh-server and two scripts:
#
#   /usr/local/bin/agentloop-sshd           runs sshd as the workspace user
#   /usr/local/libexec/agentloop-sshd-prepare
#                                           root step at workspace start
#
# The account changes sshd needs (unlocked user, no "tty" group, /run/sshd)
# are made by agentloop-sshd-prepare when a workspace starts, not here:
# envbuilder installs features in name order, so this local feature runs
# before the repo's own features, which may still create the user or the
# group afterwards.
set -eu

installed=
if [ ! -x /usr/sbin/sshd ] && ! command -v sshd >/dev/null 2>&1; then
	installed=1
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
if [ -n "$installed" ]; then
	# Host keys the package generated would be the same in every container
	# of the image; agentloop-sshd makes its own per workspace. A base
	# image's own sshd keeps its keys.
	rm -f /etc/ssh/ssh_host_*
fi

install -d -m 0755 /usr/local/bin /usr/local/libexec
install -m 0755 ./agentloop-sshd /usr/local/bin/agentloop-sshd
install -m 0755 ./agentloop-sshd-prepare /usr/local/libexec/agentloop-sshd-prepare
