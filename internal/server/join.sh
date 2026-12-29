#!/bin/sh
# Connects this machine to Backplane, so that Backplane can check and update it:
#
#   curl -fsS https://backplane.example/join | sudo sh -s -- https://backplane.example CODE
#
# On Debian and Ubuntu, Backplane gets its own account. As root, it can start the normal package
# upgrade, list Docker's containers, and restart the machine if /etc/tend/reboot.toml allows that. This
# writes that file only if you ticked "Look after it at night" in Backplane.
# On Arch with arcus, it uses your login and can do what root can.
#
# It asks Backplane before it changes anything. Running it again gives the same result, and the last
# lines it prints say how to undo it.
set -eu
umask 022
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH LC_ALL=C

key='@PUBLIC_KEY@'
key_mark='backplane-join'
is_ours='index($0, key) || $NF ~ "^" mark "\r?$"' # for awk: a line with this key, or with the one from last time
account_mark='Made by the Backplane join script'
sudoers=/etc/sudoers.d/zz-backplane # the last file wins in sudo
reboot_file=/etc/tend/reboot.toml   # says that tend may restart this machine, and what it has to wait for
tend_url=https://github.com/grunclepug/tend/releases/download/v0.7.1/tend-linux-amd64
tend_sha256=0100b71f7bd39588ca7dc9b9593571e90aec5bf9d36a3f7918e67c24c4c05c03

die() {
	echo "backplane: $*" >&2
	exit 1
}

# find_arcus leaves the places where arcus is in $arcus. A package puts it in the first one.
find_arcus() {
	arcus=
	for bin in /usr/bin/arcus /usr/local/bin/arcus; do
		[ ! -e "$bin" ] || arcus="$arcus $bin"
	done
}

# check_machine finds out what kind of machine this is and which account Backplane uses on it.
check_machine() {
	[ "$(id -u)" = 0 ] || die "run this with sudo"
	[ "$(uname -m)" = x86_64 ] || die "this only works on x86_64"
	for tool in awk curl getent runuser sha256sum ssh-keygen sshd sudo visudo; do
		command -v "$tool" >/dev/null || die "$tool isn't installed"
	done
	[ ! -e /etc/proxmox-backup ] || die "Proxmox Backup Server can't be connected this way"
	[ ! -e /etc/pve ] || die "Proxmox VE can't be connected this way"
	! command -v midclt >/dev/null || die "TrueNAS can't be connected this way"

	system=$(. /etc/os-release && echo "$ID")
	find_arcus
	[ -z "$arcus" ] || system="$system with arcus"
	case $system in
	debian | ubuntu)
		user=backplane
		home=/var/lib/backplane
		if entry=$(getent passwd "$user"); then
			[ "$(echo "$entry" | cut -d: -f5,6)" = "$account_mark:$home" ] ||
				die "this machine has a user $user that this script didn't make"
		elif [ -e "$home" ]; then
			die "$home exists, but there is no user $user"
		fi
		;;
	'arch with arcus')
		user=${SUDO_USER:-root}
		[ "$user" != root ] || die "run this with sudo from your own login"
		home=$(getent passwd "$user" | cut -d: -f6)
		[ -x /usr/bin/tend ] || die "tend has to come from its package here: install that first"
		;;
	*) die "this only works on Debian and Ubuntu without arcus, and on Arch with arcus" ;;
	esac
}

# check_sshd reads the port and the public host keys from the settings sshd really uses.
check_sshd() {
	mkdir -p /run/sshd # sshd wants it, and with a socket it's only there after the first login
	sshd -T >"$tmp/sshd" || die "sshd's settings can't be read"
	port=$(awk 'tolower($1) == "port" { print $2; exit }' "$tmp/sshd")
	[ -n "$port" ] || die "sshd's port can't be read"
	n=0
	for file in $(awk 'tolower($1) == "hostkey" { print $2 }' "$tmp/sshd"); do
		n=$((n + 1))
		ssh-keygen -y -P '' -f "$file" >"$tmp/host_key.$n" 2>/dev/null || rm -f "$tmp/host_key.$n"
	done
	cat "$tmp"/host_key.* 2>/dev/null | grep -q '^ssh-ed25519 ' || die "sshd has no ed25519 host key that can be read"
}

# find_address asks for the address this machine uses to reach Backplane. Only IPv4, because IPv6
# addresses often change.
find_address() {
	address=$(curl -4 -fsS -o /dev/null -w '%{local_ip}' "$url/join") || die "$url doesn't answer"
	case $address in
	127.*) # Backplane runs here, and perhaps in a container that can't use this address
		address=$(ip -4 route get 192.0.2.1 | awk '{ for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1) }')
		;;
	esac
}

# ask sends Backplane what it has to know about this machine and leaves the answer in $tmp/answer.
ask() {
	path=$1
	set --
	for file in "$tmp"/host_key.*; do
		set -- "$@" --data-urlencode "host_key@$file"
	done
	status=$(curl -4 -sS -m 120 -o "$tmp/answer" -w '%{http_code}' "$@" \
		--data-urlencode "code=$code" \
		--data-urlencode "name=$(uname -n)" \
		--data-urlencode "user=$user" \
		--data-urlencode "address=$address" \
		--data-urlencode "port=$port" \
		--data-urlencode "boot_id=$(cat /proc/sys/kernel/random/boot_id)" \
		"$url$path") || die "$url doesn't answer"
	[ "$status" = 200 ] && return
	case $path$status in
	/join4??) # Backplane refused. After any other answer it may have saved this machine.
		if restore_key && [ -n "$old" ]; then
			echo "The old line of Backplane's key is back in $home/.ssh/authorized_keys."
			[ -z "$kept" ] || echo "It has limits. Check that they still let Backplane in."
		fi
		restore_nights
		;;
	esac
	die "$(head -c 1000 "$tmp/answer") ($status)"
}

# read_nights sees in the answer whether this machine restarts at night. Then it leaves the text for
# $reboot_file in $tmp/reboot.toml, or an empty line if there is nothing to wait for.
read_nights() {
	nights=
	changed= # by set_nights
	aside=
	[ "$(sed -n 2p "$tmp/answer")" = 'It restarts at night.' ] || return 0
	[ -e "$reboot_file" ] || [ ! -L "$reboot_file" ] ||
		die "$reboot_file is a link to a file that isn't there. Correct or remove it, then run this again."
	nights=yes
	sed 1,2d "$tmp/answer" >"$tmp/reboot.toml"
}

is_tend() {
	echo "$tend_sha256  $1" | sha256sum -c >/dev/null 2>&1
}

# get_tend leaves the tend to install in $tmp/tend, unless a package takes care of it.
get_tend() {
	tend=/usr/bin/tend
	[ ! -x "$tend" ] || return 0
	tend=/usr/local/bin/tend
	if is_tend "$tend"; then
		cp "$tend" "$tmp/tend"
	else
		curl -fsSL -m 600 -o "$tmp/tend" "$tend_url" || die "tend can't be downloaded"
		is_tend "$tmp/tend" || die "the download of tend is damaged"
	fi
}

# as_login runs a command the way a login of the account does. tend refuses to run as root, and the checks
# in $reboot_file would see another home and other rights.
as_login() {
	runuser -u "$user" -- env -i HOME="$home" USER="$user" LOGNAME="$user" PATH="$PATH" "$@"
}

allow() {
	echo "$user ALL=(root) NOPASSWD: $*"
}

# rules prints what the account may do as root.
rules() {
	echo "# Made by the Backplane join script, which replaces this file when it runs again."
	allow "$tend exec-system -proto 1 -op probe"
	allow "$tend exec-system -proto 1 -op containers" # also for a Docker that is installed later
	allow "$tend exec-system -proto 1 -op reboot"     # does nothing until root allows it in /etc/tend/reboot.toml
	if [ "$system" != 'arch with arcus' ]; then
		allow "$tend exec-system -proto 1 -op apt-upgrade"
	else
		allow "$tend exec-system -proto 1 -op pacman-upgrade"
		allow "$tend exec-system -proto 1 -op pacman-deps -- *"
		allow "$tend exec-system -proto 1 -op pacman-install-aur -- *"
		allow "$tend exec-system -proto 1 -op pacman-remove -- *"
		for bin in $arcus; do # tend starts the one PATH has first, Backplane the packaged one
			allow "$bin exec-system --proto 1 --op stage -- *"
		done
	fi
}

# For awk: read the options in front of Backplane's key, split like sshd does it. Four lines come out: what is
# wrong with them, whether the key is held to tend's gate or even to reading, the limits to keep (the addresses
# it works from, and the day it ends), and the names of the options that get lost, without those that restrict has.
read_options='
function is_key(text, part) {
	return split(text, part) > 1 && part[1] ~ /^(ssh-(ed25519|rsa)|ecdsa-sha2-nistp(256|384|521))$/ && part[2] ~ /^AAAA[A-Za-z0-9+\/]+=*$/ && (part[2] != ours[2] || part[1] == ours[1])
}
BEGIN { split(key, ours) }
{
	sub(/\r$/, "")
	sub(/^[ \t]+/, "")
}
/^(#|$)/ { next }
{
	limits = ""
	quoted = 0
	start = 1
	end = (is_key($0) ? 0 : length($0))
	for (i = 1; i <= end; i++) {
		c = substr($0, i, 1)
		if (c == "\\" && substr($0, i + 1, 1) == "\"")
			i++
		else if (c == "\"")
			quoted = !quoted
		else if (!quoted && c ~ /[, \t]/) {
			option = substr($0, start, i - start)
			start = i + 1
			plain = tolower(option)
			gsub(/\\"/, "?", plain)
			name = plain
			sub(/=.*/, "", name)
			if (plain !~ /^((no-)?(pty|port-forwarding|agent-forwarding|x11-forwarding|user-rc|touch-required|verify-required)|restrict)?$/ && plain !~ /^(from|expiry-time|environment|permitopen|permitlisten|tunnel)="[^"]*"$/ && plain !~ /^command="[^" \t]*tend[ \t]+gate([ \t]+--?read-only)?[ \t]*"$/)
				unreadable = 1
			if (name ~ /^(from|command)$/ && seen[NR, name]++)
				unreadable = 1
			if (name == "command")
				held = (held == "read-only" || plain ~ /-read-only/ ? "read-only" : "gate")
			if (name ~ /^(from|expiry-time)$/)
				limits = limits "," option
			else if (name !~ /^(command|restrict|no-(pty|port-forwarding|agent-forwarding|x11-forwarding|user-rc))$/)
				lost[name]
			if (c != ",")
				break
		}
	}
	if (end && !is_key(substr($0, i)))
		unreadable = 1
	if (lines++ && limits != kept)
		different = 1
	kept = limits
}
END {
	print (unreadable ? "unreadable" : different ? "different" : "")
	print held
	print kept
	for (name in lost) {
		gsub(/[^a-z0-9-]/, "", name)
		names = names " " name
	}
	print names
}'

# read_old_key looks at the line of Backplane's key from last time. sshd ignores a line with a mistake in it, one
# with cert-authority or principals= is only for certificates, and a key gets in if any of its lines allows it.
# So a limit that is mistyped, or only on some of the lines, is for somebody to sort out: a new line would let
# the key in from everywhere, or shut it out. The same goes for a key that starts another command.
read_old_key() {
	old=$(runuser -u "$user" -- awk -v key="${key#* }" -v mark="$key_mark" "$is_ours" "$home/.ssh/authorized_keys" 2>/dev/null) || true
	printf '%s\n' "$old" | awk -v key="$key" "$read_options" >"$tmp/options"
	{
		IFS= read -r wrong
		IFS= read -r held
		IFS= read -r kept
		read -r lost
	} <"$tmp/options"
	case $wrong in
	unreadable) die "the line with Backplane's key in $home/.ssh/authorized_keys has something in it that this script doesn't understand, perhaps a mistake. Correct or remove that line, then run this again." ;;
	different) die "several lines in $home/.ssh/authorized_keys have Backplane's key, with different limits. Leave only the right one, then run this again." ;;
	esac
}

# find_gate leaves the options for Backplane's key in $options. Where tend has a gate, the key can only
# start that: it knows every command Backplane sends and refuses all others. A key that could only read
# stays that way, and one that was limited never gets a shell back. A key that only worked from some addresses,
# or until some day, stays that way too.
find_gate() {
	options="restrict$kept"
	if runuser -u "$user" -- env SSH_ORIGINAL_COMMAND=true "$tend" gate >/dev/null 2>&1; then
		gate="$tend gate"
		[ "$held" != read-only ] || gate="$gate --read-only"
		options="$options,command=\"$gate\""
		return
	fi
	[ -z "$held" ] || die "Backplane's key can only start 'tend gate' here, but this tend has none. Update tend first, or remove the line with that key from $home/.ssh/authorized_keys to give it a shell again."
	echo "This tend can't limit Backplane's key, which can run any command as $user. Use Connect again when there is a newer tend."
}

# add_key runs as the account. It replaces the line from last time and any other one with this key.
# The file from before stays as $file.before-join. That is a link, so it needs no space on a full disk.
add_key() {
	runuser -u "$user" -- sh -euc '
		umask 077
		mkdir -p "$1/.ssh"
		file=$(readlink -f "$1/.ssh/authorized_keys")
		touch "$file"
		rm -f "$file.before-join"
		ln "$file" "$file.before-join"
		new=$(mktemp "$file.XXXXXX")
		trap "rm -f \"\$new\"" EXIT
		awk -v key="${2#* }" -v mark="$3" "!($5)" "$file" >"$new"
		printf "%s %s %s\n" "$4" "$2" "$3" >>"$new"
		mv -f "$new" "$file"
	' sh "$home" "$key" "$key_mark" "$options" "$is_ours"
}

restore_key() {
	runuser -u "$user" -- sh -euc '
		file=$(readlink -f "$1/.ssh/authorized_keys")
		mv -f "$file.before-join" "$file"
	' sh "$home"
}

forget_old_key() {
	runuser -u "$user" -- sh -euc '
		file=$(readlink -f "$1/.ssh/authorized_keys")
		rm -f "$file.before-join"
	' sh "$home"
}

# is_set reports whether $reboot_file already has the text it should get.
is_set() {
	[ -e "$reboot_file" ] && [ "$(cat "$tmp/reboot.toml")" = "$(cat "$reboot_file")" ]
}

# set_nights allows restarts in $reboot_file. A file that is there already stays, unless Backplane sent
# another text. Then the old one is kept next to it, with the time in its name.
set_nights() {
	[ -n "$nights" ] || return 0
	sent=yes
	grep -q . "$tmp/reboot.toml" || {
		sent=
		echo 'enabled = true' >"$tmp/reboot.toml"
	}
	if { [ -n "$sent" ] || [ ! -e "$reboot_file" ]; } && ! is_set; then
		mkdir -p "${reboot_file%/*}"
		if [ -e "$reboot_file" ]; then
			copy=$reboot_file.$(date +%Y%m%d-%H%M%S)
			cp -Pp "$reboot_file" "$copy"
			aside=$copy # only now, because a full disk leaves half a copy
		fi
		changed=yes
		install -o root -g root -m 0644 "$tmp/reboot.toml" "$reboot_file.new"
		mv -f "$reboot_file.new" "$reboot_file"
	fi
	if ! as_login "$tend" reboot -n >"$tmp/said" 2>&1; then
		die "tend can't work with $reboot_file: $(head -c 1000 "$tmp/said")"
	fi
	if grep -q '^off' "$tmp/said"; then
		echo "Backplane can't restart this machine: $reboot_file turns restarts off, and an empty text leaves it alone. Change the file, or give Backplane a text for it."
		return
	fi
	echo "Backplane may restart this machine at night. Asked right now, tend says: $(cat "$tmp/said")"
	if grep -q '^no restart is due' "$tmp/said" && grep -q '^[[:space:]]*\[\[busy\]\]' "$reboot_file"; then
		echo "So it didn't try the checks in $reboot_file. Run them once yourself, as $user."
	fi
}

# restore_nights takes back what set_nights changed. Whatever stops the script before the last request calls it.
restore_nights() {
	if [ -n "$aside" ]; then
		mv -f "$aside" "$reboot_file"
	elif [ -n "$changed" ]; then
		rm -f "$reboot_file"
	fi
	aside=
	changed=
}

undo() {
	echo
	echo "To undo this, delete the machine in Backplane and run:"
	if [ -n "$aside" ] && [ -e "$aside" ]; then
		echo "  sudo mv $aside $reboot_file"
	elif [ -n "$nights" ] && is_set; then
		echo "  sudo rm $reboot_file"
	fi
	if [ "$system" = 'arch with arcus' ]; then
		echo "  sudo rm $sudoers"
		echo "  sed -i --follow-symlinks '/ $key_mark\$/d' ~/.ssh/authorized_keys"
	else
		[ "$tend" = /usr/bin/tend ] || sudoers="$sudoers $tend"
		echo "  sudo rm $sudoers"
		echo "  sudo userdel -r $user"
	fi
}

main() {
	[ $# = 2 ] || die "copy the whole line from Backplane"
	url=${1%/}
	code=$2
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 130' HUP INT TERM # not every sh runs the line above then
	check_machine
	check_sshd
	find_address
	ask /join/check
	read_nights
	get_tend
	if [ -n "$nights" ] && [ ! -e "$tmp/tend" ] && getent passwd "$user" >/dev/null; then
		as_login "$tend" reboot -h >/dev/null 2>&1 || die "this tend can't restart the machine: update it to 0.7.0 or newer first"
	fi
	read_old_key
	[ -z "$nights" ] || [ "$held" != read-only ] ||
		die "Backplane's key can only read here, so nobody can look after this machine at night. Remove '--read-only' from its line in $home/.ssh/authorized_keys, or get a line without that tick."
	rules >"$tmp/sudoers"
	visudo -cf "$tmp/sudoers" >/dev/null || die "sudo doesn't accept the rules for tend"

	# Nothing has changed up to here.
	trap 'restore_nights || true; undo; rm -rf "$tmp"' EXIT
	getent passwd "$user" >/dev/null || useradd --system --user-group --password '*' --comment "$account_mark" \
		--create-home --home-dir "$home" --shell /bin/sh "$user"
	if [ -e "$tmp/tend" ]; then
		install -o root -g root -m 0755 "$tmp/tend" "$tend.new"
		mv -f "$tend.new" "$tend"
	fi
	find_gate
	install -o root -g root -m 0440 "$tmp/sudoers" "$sudoers.new" # sudo skips names with a dot
	mv -f "$sudoers.new" "$sudoers"
	[ "$(runuser -u "$user" -- sudo -k -n "$tend" exec-system -proto 1 -op probe)" = ok ] ||
		die "sudo doesn't let $user start tend"
	set_nights

	trap 'forget_old_key || true; restore_nights || true; undo; rm -rf "$tmp"' EXIT
	add_key
	[ -z "$lost" ] || echo "Backplane's key had options that are gone now: $lost. Add them again in $home/.ssh/authorized_keys if you need them."
	# Without an answer everything stays, because Backplane may have saved this machine.
	trap 'forget_old_key || true; undo; rm -rf "$tmp"' EXIT
	ask /join
	cat "$tmp/answer"
}

# The last line starts everything, so a download that breaks off does nothing.
main "$@" </dev/null
