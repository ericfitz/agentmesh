#!/usr/bin/env bash
# Makes the local development CA and the server certificate that the compose
# setup's server uses for TLS.
#
#   scripts/local-tls.sh
#
# Produces, with a P-256 key for each:
#   ~/.keys/agentmesh-dev-ca.key      the CA private key (mode 0600)
#   ~/.keys/agentmesh-dev-server.key  the server private key (mode 0600)
#   .local/tls/ca.crt                 the CA certificate (public, 3 years)
#   .local/tls/server.crt             the server certificate (public, 1 year)
# The CA certificate is a CA with path length 0 (critical), key usages
# keyCertSign and cRLSign, extended key usage serverAuth, and critical name
# constraints: DNS localhost, 127.0.0.1 and ::1 permitted; the subdomains of
# localhost (.localhost) excluded. The server certificate names localhost,
# 127.0.0.1 and ::1 in its subject alternative names, is CA:FALSE and has the
# extended key usage serverAuth alone. Only the server key is ever mounted
# into a container; the CA key never is. Never add ca.crt to a system trust
# store: it is for the client profile's trust setting only.
#
# The keys are the authoritative state and the certificates are derived from
# them. The script never replaces or deletes a key: it makes a key only when
# its file is absent (the CA key first, then the server key, so an interrupted
# run leaves no new key or the CA key alone, and the next run makes the server
# key). A key that is present must be exactly one plain PEM PRIVATE KEY or
# EC PRIVATE KEY block (an allow list: no encrypted form, DER, byte-order mark
# or other text) holding an unencrypted P-256 key; otherwise the run is
# refused, naming the file and the fix (remove it, or for the CA key both
# keys). A present server key with no CA key, and two keys that are the same
# key, are refused too. Every openssl command that reads a key gets
# -passin pass: and no stdin, so none can prompt.
#
# The keys are per user (the keys directory); the certificates are per
# checkout (.local/tls; a local directory writable by group or others, as under
# umask 002, is refused with the chmod go-w fix), so a second checkout
# re-issues its own certificates from the same keys. A certificate is
# re-issued from its key (the CA certificate with the same subject) when it is
# missing or unparseable, is not exactly one PEM CERTIFICATE block, is not
# owned by you or is writable by group or others (the new file is mode 0644),
# is within a day of expiring (openssl x509 -checkend 86400), does not belong
# to its key, is not a P-256 certificate, does not match the profile below, or
# does not chain to the CA (the CA's own signature is checked too).
#
# The profile is compared extension by extension (openssl x509 -ext, with
# whitespace normalized and the subject alternative names sorted) against a
# throwaway reference certificate that this run builds from the same
# configuration, so the two cannot drift apart.
#
# Preconditions, checked first: OpenSSL 3.0 or newer from the OpenSSL project
# (LibreSSL is refused); the keys directory a real directory owned by you, of
# mode 700; the certificate directory not a symlink, owned by you and not
# writable by group or others. A key file that exists must be a regular file of
# mode 600; a certificate destination must be absent or a regular file (a
# symlink or directory is refused naming it). Everything is checked before any
# key is made. No key content is printed; the stderr of an openssl command
# whose input is a key file is shown only for the commands that make or sign
# (it holds no key content).
#
# State: a second run changes nothing. Overlapping runs are serialized by the
# lock directory <keys>/.agentmesh-dev-tls.lock (the keys' scope): a run that
# finds it stops naming it. The lock is never taken over. Nothing is swept: the
# script removes only what this run made, because a name match cannot prove
# ownership. This run's scratch directory is inside the lock. A killed run
# leaves its lock (with its scratch, which may hold a partial key) and possibly
# temporary certificate files (.ca.crt.XXXXXX, .server.crt.XXXXXX) beside the
# certificates; the next run refuses on the lock and says so. If no run is
# going, remove the lock directory, and the temporary files if you like. Every
# file is built in the scratch directory (keys) or a temporary file made in the
# destination directory by mktemp (certificates) and moved into place; keys go
# first, then certificates. A run that failed midway is finished by the next: a
# key replaced without its certificate, or the reverse, fails the profile or
# chain check and is re-issued.
#
# Self-test overrides, honored only when AGENTMESH_KEYS_SELFTEST=1:
# AGENTMESH_KEYS_DIR and AGENTMESH_LOCAL_DIR (both required),
# AGENTMESH_TLS_SERVER_DAYS (server certificate validity, 1 to 400; the
# default is 365) and AGENTMESH_TLS_HOLD_SECONDS (hold the lock that long
# after taking it, 0 to 60).
set -euo pipefail
set +xv
set +a
umask 077

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

die() {
	echo "local-tls: $*" >&2
	exit 1
}

[[ $# -eq 0 ]] || die "usage: local-tls.sh (no arguments)"

# Self-test mode is one switch: with AGENTMESH_KEYS_SELFTEST=1 both directories
# are required; without it, no self-test setting may be set.
if [[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 ]]; then
	for v in AGENTMESH_KEYS_DIR AGENTMESH_LOCAL_DIR; do
		[[ -n ${!v:-} ]] || die "self-test mode (AGENTMESH_KEYS_SELFTEST=1) needs $v"
	done
else
	[[ -z ${AGENTMESH_KEYS_SELFTEST:-} ]] || die "AGENTMESH_KEYS_SELFTEST is set to something other than 1"
	for v in AGENTMESH_KEYS_DIR AGENTMESH_LOCAL_DIR AGENTMESH_TLS_SERVER_DAYS AGENTMESH_TLS_HOLD_SECONDS; do
		[[ -z ${!v:-} ]] || die "$v is set but AGENTMESH_KEYS_SELFTEST is not 1; the self-test settings are for self-tests only"
	done
fi
server_days=365
if [[ -n ${AGENTMESH_TLS_SERVER_DAYS:-} ]]; then
	if ! [[ $AGENTMESH_TLS_SERVER_DAYS =~ ^[1-9][0-9]{0,2}$ ]] || ((AGENTMESH_TLS_SERVER_DAYS > 400)); then
		die "AGENTMESH_TLS_SERVER_DAYS $AGENTMESH_TLS_SERVER_DAYS is not a number from 1 to 400"
	fi
	server_days=$AGENTMESH_TLS_SERVER_DAYS
fi
hold=0
if [[ -n ${AGENTMESH_TLS_HOLD_SECONDS:-} ]]; then
	if ! [[ $AGENTMESH_TLS_HOLD_SECONDS =~ ^[0-9]{1,2}$ ]] || ((10#$AGENTMESH_TLS_HOLD_SECONDS > 60)); then
		die "AGENTMESH_TLS_HOLD_SECONDS $AGENTMESH_TLS_HOLD_SECONDS is not a number from 0 to 60"
	fi
	hold=$((10#$AGENTMESH_TLS_HOLD_SECONDS))
fi
ca_days=1095

# shellcheck source=scripts/lib/filestat.sh
. "$repo/scripts/lib/filestat.sh"

keys_dir=${AGENTMESH_KEYS_DIR:-$HOME/.keys}
local_dir=${AGENTMESH_LOCAL_DIR:-$repo/.local}

# OpenSSL 3.0 or newer, the OpenSSL project's build (LibreSSL refused).
command -v openssl >/dev/null 2>&1 || die "openssl is not on PATH; OpenSSL 3.0 or newer is required"
"$repo/scripts/check-tools.sh" openssl >/dev/null || die "$(command -v openssl) does not meet OpenSSL 3.0 or newer from the OpenSSL project (see the line above)"
[[ $(openssl version) == "OpenSSL "* ]] || die "$(command -v openssl) is not the OpenSSL project's build"

# dir_ok DIR: not a symlink, owned by this user, not writable by group or others.
dir_ok() {
	[[ -d $1 && ! -L $1 ]] || die "$1 does not exist or is a symlink"
	[[ -O $1 ]] || die "$1 is not owned by you"
	local m
	m=$(file_mode "$1") || die "cannot read the mode of $1"
	((8#$m & 8#022)) && die "$1 is writable by group or others (mode $m); remove that with chmod go-w"
	return 0
}

dir_ok "$keys_dir"
kmode=$(file_mode "$keys_dir") || die "cannot read the mode of $keys_dir"
[[ $kmode == 700 ]] || die "keys directory $keys_dir has mode $kmode; it must be 700"
[[ ! -L $local_dir ]] || die "$local_dir is a symlink"

ca_key=$keys_dir/agentmesh-dev-ca.key
srv_key=$keys_dir/agentmesh-dev-server.key
tls_dir=$local_dir/tls
ca_crt=$tls_dir/ca.crt
srv_crt=$tls_dir/server.crt
lock_dir=$keys_dir/.agentmesh-dev-tls.lock

# check_destinations: every file this run may replace is absent or a regular
# file; a key that exists has mode 600.
check_destinations() {
	local f fmode
	for f in "$ca_key" "$srv_key" "$ca_crt" "$srv_crt"; do
		if [[ -e $f || -L $f ]]; then
			[[ -f $f && ! -L $f ]] || die "$f is not a regular file (a symlink or directory is refused); remove it and run again"
		fi
	done
	for f in "$ca_key" "$srv_key"; do
		if [[ -e $f ]]; then
			fmode=$(file_mode "$f") || die "cannot read the mode of $f"
			[[ $fmode == 600 ]] || die "$f has mode $fmode; it must be 600 (fix it with chmod 600, then run again)"
		fi
	done
}
if [[ -e $local_dir ]]; then dir_ok "$local_dir"; fi
if [[ -e $tls_dir || -L $tls_dir ]]; then dir_ok "$tls_dir"; fi
check_destinations

own_lock=0
work=""
temps=()
cleanup() {
	# A second signal must not skip the lock removal.
	trap '' INT TERM HUP
	local t
	for t in ${temps[@]+"${temps[@]}"}; do rm -f "$t"; done
	if [[ -n $work ]]; then rm -rf "$work"; fi
	if ((own_lock)); then rmdir "$lock_dir" 2>/dev/null || true; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

if ! lock_err=$(mkdir "$lock_dir" 2>&1); then
	if [[ -e $lock_dir || -L $lock_dir ]]; then
		die "another run holds the lock $lock_dir. If no run is going, remove that directory (it may hold a killed run's partial keys); temporary files named .ca.crt.XXXXXX or .server.crt.XXXXXX in $tls_dir may be removed too"
	fi
	die "could not create the lock directory $lock_dir: $lock_err"
fi
own_lock=1
if ((hold > 0)); then sleep "$hold"; fi

mkdir -p "$tls_dir"
dir_ok "$local_dir"
dir_ok "$tls_dir"
check_destinations

# The scratch directory lives inside the lock directory, which this run created
# and owns (mode 700 through the umask). Nothing is swept: a name match cannot
# prove ownership, so the script removes only what this run made.
work=$lock_dir/work
mkdir "$work"

# osl DESCRIPTION OPENSSL-ARGS...: runs openssl quietly and, on failure, stops
# showing its stderr (a diagnostic; it holds no key content).
osl() {
	local desc=$1
	shift
	openssl "$@" >/dev/null 2>"$work/err" </dev/null || die "$desc failed: $(head -c 600 "$work/err" | tr '\n' ' ')"
}

# --- Reading existing state: quiet checks; unparseable input just fails them. ---
ec_p256() { [[ $1 == *"ASN1 OID: prime256v1"* ]]; }

pub_of_key() { openssl pkey -in "$1" -passin pass: -pubout 2>/dev/null </dev/null; }
# point_of_key KEY: the public point in uncompressed form, so two encodings of
# one key compare equal.
point_of_key() { openssl ec -in "$1" -passin pass: -pubout -conv_form uncompressed 2>/dev/null </dev/null; }
pub_of_cert() { openssl x509 -in "$1" -noout -pubkey 2>/dev/null; }

# key_ok KEY: an unencrypted P-256 private key that openssl reads without a
# prompt (no tty, an empty password, no stdin).
key_ok() {
	local pub text
	[[ -f $1 ]] || return 1
	# Allow list: one plain PEM PRIVATE KEY or EC PRIVATE KEY block and nothing
	# else (so no encrypted form, and nothing openssl could prompt for).
	pem_block "$1" "PRIVATE KEY" "EC PRIVATE KEY" || return 1
	pub=$(openssl pkey -in "$1" -passin pass: -pubout 2>/dev/null </dev/null) || return 1
	[[ -n $pub ]] || return 1
	text=$(openssl pkey -pubin -noout -text <<<"$pub" 2>/dev/null) || return 1
	ec_p256 "$text"
}

# pem_block FILE LABEL...: exactly one PEM block whose label is one of LABELs
# (BEGIN and END agree), with no header lines (Proc-Type, DEK-Info) and nothing
# else in the file but whitespace: an allow list, so DER, a byte-order mark,
# leading NULs, a PKCS#12 bundle or extra text are all refused.
pem_block() {
	local f=$1 labels
	shift
	# Only plain ASCII text characters: awk on some systems drops a byte-order
	# mark, and a NUL would vanish in a shell string, so count the rest by bytes.
	(($(LC_ALL=C tr -d 'A-Za-z0-9+/=\r\n\t -' <"$f" 2>/dev/null | wc -c) == 0)) || return 1
	labels=$(IFS='|'; echo "$*")
	awk -v labels="$labels" '
		BEGIN { n = split(labels, arr, "|") }
		{ sub(/\r$/, "") }
		s == 0 { if ($0 ~ /^[ \t]*$/) next
			for (i = 1; i <= n; i++) if ($0 == "-----BEGIN " arr[i] "-----") { want = "-----END " arr[i] "-----"; s = 1; b++ }
			if (s == 1) next
			bad = 1; exit }
		s == 1 { if ($0 == want) { s = 2; e++; next }
			if ($0 ~ /^[A-Za-z0-9+\/=]*$/) next
			bad = 1; exit }
		s == 2 { if ($0 ~ /^[ \t]*$/) next
			bad = 1; exit }
		END { if (bad) exit 1; exit !(b == 1 && e == 1 && s == 2) }
	' "$f" 2>/dev/null
}

# ext_names CRT: the extension names present, sorted.
ext_names() {
	openssl x509 -in "$1" -noout -text 2>/dev/null |
		awk '/^ +X509v3 extensions:/ { f = 1; next }
			f && /^ {12}[^ ]/ { sub(/^ +/, ""); sub(/:.*/, ""); print }
			f && /^ {4}[^ ]/ { f = 0 }' | LC_ALL=C sort | paste -sd'|' -
}

# ext_sig CRT NAME [sort]: the extension's criticality and body, normalized.
ext_sig() {
	local out first crit body
	out=$(openssl x509 -in "$1" -noout -ext "$2" 2>/dev/null) || return 1
	first=${out%%$'\n'*}
	crit=plain
	[[ $first == *critical ]] && crit=critical
	body=$(printf '%s\n' "$out" | tail -n +2 | tr ',' '\n' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d')
	if [[ ${3:-} == sort ]]; then body=$(printf '%s\n' "$body" | LC_ALL=C sort); fi
	printf '%s|%s\n' "$crit" "$(printf '%s\n' "$body" | paste -sd'|' -)"
}

# profile_ok CRT REF EXT...: every named extension equals the reference's.
profile_ok() {
	local crt=$1 ref=$2 e a b mode
	shift 2
	[[ $(ext_names "$crt") == "$(ext_names "$ref")" ]] || return 1
	for e in "$@"; do
		mode=""
		[[ $e == subjectAltName ]] && mode="sort"
		# shellcheck disable=SC2086 # an empty mode must expand to nothing
		a=$(ext_sig "$crt" "$e" $mode) || return 1
		# shellcheck disable=SC2086
		b=$(ext_sig "$ref" "$e" $mode) || return 1
		[[ $a == "$b" ]] || return 1
	done
}

# cert_key_ok CRT KEY: not within a day of expiring, a P-256 key that belongs to KEY.
cert_key_ok() {
	local a b text m
	[[ -f $1 && -f $2 ]] || return 1
	# One certificate, owned by you and not writable by others (else re-issued at 0644).
	pem_block "$1" CERTIFICATE || return 1
	[[ -O $1 ]] || return 1
	# An unreadable mode is an error, never a reason to re-issue.
	m=$(file_mode "$1") || die "cannot read the mode of $1"
	(((8#$m & 8#022) == 0)) || return 1
	openssl x509 -in "$1" -noout -checkend 86400 >/dev/null 2>&1 || return 1
	a=$(pub_of_cert "$1") || return 1
	b=$(pub_of_key "$2") || return 1
	[[ -n $a && $a == "$b" ]] || return 1
	text=$(openssl pkey -pubin -noout -text <<<"$a" 2>/dev/null) || return 1
	ec_p256 "$text"
}

# --- Writing: configuration, keys, serials, certificates. ---
write_ca_cnf() {
	cat >"$1" <<'CNF'
[req]
distinguished_name = dn
x509_extensions = ext
prompt = no
[dn]
CN = agentmesh local development CA
[ext]
basicConstraints = critical,CA:TRUE,pathlen:0
keyUsage = critical,keyCertSign,cRLSign
extendedKeyUsage = serverAuth
subjectKeyIdentifier = hash
nameConstraints = critical,permitted;DNS:localhost,permitted;IP:127.0.0.1/255.255.255.255,permitted;IP:::1/ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff,excluded;DNS:.localhost
CNF
}

write_server_cnf() {
	cat >"$1" <<'CNF'
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature
extendedKeyUsage = serverAuth
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid
subjectAltName = DNS:localhost,IP:127.0.0.1,IP:::1
CNF
}

new_key() {
	osl "making a key" genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1"
	chmod 600 "$1"
}

# next_serial: sets $serial from random bytes, checking the generator's status.
serial=""
next_serial() {
	local hex
	hex=$(openssl rand -hex 15 2>"$work/err") || die "openssl rand (the certificate serial) failed: $(head -c 600 "$work/err" | tr '\n' ' ')"
	[[ $hex =~ ^[0-9a-f]{30}$ ]] || die "openssl rand gave an unexpected serial value"
	serial=0x7$hex
}

# issue_ca KEY OUT DAYS: a self-signed CA certificate from KEY.
issue_ca() {
	next_serial
	osl "making the CA certificate" req -x509 -new -key "$1" -passin pass: -config "$work/ca.cnf" -days "$3" -set_serial "$serial" -out "$2"
}

# issue_server KEY CACRT CAKEY OUT DAYS: a server certificate from KEY.
issue_server() {
	next_serial
	osl "making the server certificate request" req -new -key "$1" -passin pass: -subj "/CN=localhost" -out "$work/server.csr"
	osl "signing the server certificate" x509 -req -in "$work/server.csr" -CA "$2" -CAkey "$3" -passin pass: -days "$5" \
		-set_serial "$serial" -extfile "$work/server.cnf" -out "$4"
}

write_ca_cnf "$work/ca.cnf"
write_server_cnf "$work/server.cnf"

# A throwaway reference built from the same configuration: the profile.
mkdir "$work/ref"
new_key "$work/ref/ca.key"
issue_ca "$work/ref/ca.key" "$work/ref/ca.crt" 1
new_key "$work/ref/server.key"
issue_server "$work/ref/server.key" "$work/ref/ca.crt" "$work/ref/ca.key" "$work/ref/server.crt" 1
ref_subject=$(openssl x509 -in "$work/ref/ca.crt" -noout -subject)

# --- Decisions: keys first (authoritative), then each certificate from its key. ---
# The script never replaces or deletes a key: a key is made only when its file
# is absent, and anything ambiguous is refused, naming the file and the fix.
ca_present=0 srv_present=0
if [[ -e $ca_key ]]; then ca_present=1; fi
if [[ -e $srv_key ]]; then srv_present=1; fi
if ((ca_present)) && ! key_ok "$ca_key"; then
	die "$ca_key is not an unencrypted P-256 private key in a single plain PEM block; remove both keys ($ca_key and $srv_key) to make new ones, then run again"
fi
if ((srv_present)) && ! key_ok "$srv_key"; then
	die "$srv_key is not an unencrypted P-256 private key in a single plain PEM block; remove it to make a new one, then run again"
fi
if ((srv_present && !ca_present)); then
	die "the CA key $ca_key is absent but the server key $srv_key is present; remove the server key too: a new CA needs a new server key"
fi
if ((ca_present && srv_present)); then
	ca_point=$(point_of_key "$ca_key") || ca_point=""
	srv_point=$(point_of_key "$srv_key") || srv_point=""
	[[ -n $ca_point ]] || die "$ca_key could not be converted to compare it with the server key (unreadable); remove both keys to make new ones, then run again"
	[[ -n $srv_point ]] || die "$srv_key could not be converted to compare it with the CA key (unreadable); remove it to make a new one, then run again"
	if [[ $ca_point == "$srv_point" ]]; then
		die "$ca_key and $srv_key are the same key. If the server key was already mounted or copied anywhere, that copy holds the CA's signing key: remove both keys (rotating the CA), run again, and reinstall ca.crt wherever it is trusted"
	fi
fi
new_ca_key=$((1 - ca_present))
new_srv_key=$((1 - srv_present))

if ((new_ca_key)); then
	new_key "$work/ca.key"
	eff_ca_key=$work/ca.key
else
	eff_ca_key=$ca_key
fi
if ((new_srv_key)); then
	new_key "$work/server.key"
	eff_srv_key=$work/server.key
else
	eff_srv_key=$srv_key
fi

make_ca_crt=$new_ca_key
if ((!make_ca_crt)); then
	cert_key_ok "$ca_crt" "$eff_ca_key" || make_ca_crt=1
fi
if ((!make_ca_crt)); then
	[[ $(openssl x509 -in "$ca_crt" -noout -subject 2>/dev/null) == "$ref_subject" ]] || make_ca_crt=1
fi
if ((!make_ca_crt)); then
	profile_ok "$ca_crt" "$work/ref/ca.crt" basicConstraints keyUsage extendedKeyUsage nameConstraints || make_ca_crt=1
fi
if ((!make_ca_crt)); then
	openssl verify -check_ss_sig -CAfile "$ca_crt" "$ca_crt" >/dev/null 2>&1 || make_ca_crt=1
fi
if ((make_ca_crt)); then
	issue_ca "$eff_ca_key" "$work/ca.crt" "$ca_days"
	eff_ca_crt=$work/ca.crt
else
	eff_ca_crt=$ca_crt
fi

make_srv_crt=$new_srv_key
if ((!make_srv_crt)); then
	cert_key_ok "$srv_crt" "$eff_srv_key" || make_srv_crt=1
fi
if ((!make_srv_crt)); then
	profile_ok "$srv_crt" "$work/ref/server.crt" basicConstraints keyUsage extendedKeyUsage subjectAltName || make_srv_crt=1
fi
if ((!make_srv_crt)); then
	openssl verify -CAfile "$eff_ca_crt" "$srv_crt" >/dev/null 2>&1 || make_srv_crt=1
fi
if ((make_srv_crt)); then
	issue_server "$eff_srv_key" "$eff_ca_crt" "$eff_ca_key" "$work/server.crt" "$server_days"
	openssl verify -CAfile "$eff_ca_crt" "$work/server.crt" >/dev/null 2>&1 ||
		die "the new server certificate does not verify against the CA"
fi

# --- Publication: keys first, then certificates, each by rename. ---
# publish_cert SRC DEST: a temporary file made by mktemp in DEST's directory,
# then renamed over DEST (which check_destinations found absent or a regular file).
publish_cert() {
	local t
	t=$(mktemp "$(dirname "$2")/.$(basename "$2").XXXXXX") || die "could not make a temporary file beside $2"
	temps+=("$t")
	cp "$1" "$t"
	chmod 644 "$t"
	mv -f "$t" "$2"
}
check_destinations
if ((new_ca_key)); then mv -f "$work/ca.key" "$ca_key"; fi
if ((new_srv_key)); then mv -f "$work/server.key" "$srv_key"; fi
if ((make_ca_crt)); then publish_cert "$work/ca.crt" "$ca_crt"; fi
if ((make_srv_crt)); then publish_cert "$work/server.crt" "$srv_crt"; fi

report() { # NAME NEWKEY NEWCRT
	local what=kept
	if (($3)); then what="re-issued"; fi
	if (($2)); then what="new key, new certificate"; fi
	echo "local-tls: $1: $what"
}
report CA "$new_ca_key" "$make_ca_crt"
report "server certificate" "$new_srv_key" "$make_srv_crt"
