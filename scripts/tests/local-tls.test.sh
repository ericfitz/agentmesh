#!/usr/bin/env bash
# Self-test for scripts/local-tls.sh. Prints one line per case and a count. Every
# case runs against temporary keys and local directories in self-test mode; the
# real ~/.keys and .local are never touched.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/local-tls.sh"
[[ -f $script ]] || { echo "local-tls.test: $script not found" >&2; exit 1; }
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/tests/stat-shim.sh
. "$here/stat-shim.sh"
# shellcheck source=scripts/lib/filestat.sh
. "$here/../lib/filestat.sh"

tmp=$(mktemp -d)
trap 'chmod -R u+rwx "$tmp" 2>/dev/null; rm -rf "$tmp"' EXIT

real_openssl=$(command -v openssl)

run=0 passed=0 failed=0 failed_names=()
out=""
rc=0

# fresh NAME: makes a keys directory (mode 700) and a local directory under $tmp
# and points the script's self-test settings at them.
fresh() {
	rm -rf "${tmp:?}/$1"
	mkdir -p "$tmp/$1/local"
	mkdir -m 700 "$tmp/$1/keys"
	base=$tmp/$1
	keys=$base/keys
	loc=$base/local
	export AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR=$keys AGENTMESH_LOCAL_DIR=$loc
	unset AGENTMESH_TLS_SERVER_DAYS AGENTMESH_TLS_HOLD_SECONDS
	cakey=$keys/agentmesh-dev-ca.key srvkey=$keys/agentmesh-dev-server.key
	cacrt=$loc/tls/ca.crt srvcrt=$loc/tls/server.crt
	lock=$keys/.agentmesh-dev-tls.lock
}

invoke() {
	set +e
	out=$("$@" 2>&1)
	rc=$?
	set -e
}

# sums prints the SHA-256 of the files named; a missing file shows as "absent".
sums() {
	local f
	for f in "$@"; do
		if [[ -f $f ]]; then shasum -a 256 "$f"; else echo "absent $f"; fi
	done
}

mode() { file_mode "$1"; }

result() {
	local name=$1 ok=$2
	run=$((run + 1))
	# A key's content must never reach the output, and a failure never prints it.
	if [[ $out == *"PRIVATE KEY"* ]]; then
		ok=0
		out="(output held private key material; not shown)"
	fi
	if ((ok)); then
		passed=$((passed + 1))
		echo "PASS $name"
	else
		failed=$((failed + 1))
		failed_names+=("$name")
		echo "FAIL $name (exit $rc): $out"
	fi
}

# verifies CRT: the server certificate chains to ca.crt.
# count PATTERN FILE: the number of matching lines (0 for none).
count() { grep -c -e "$1" "$2" || true; }

verifies() { openssl verify -CAfile "$cacrt" "$1" >/dev/null 2>&1; }

# leaf OUT CA_CRT CA_KEY LEAF_KEY SERIAL SAN EKU: a certificate signed by the
# given CA, for experiments the CA must or must not vouch for.
leaf() {
	local o=$1 cacrt_=$2 cakey_=$3 lkey=$4 serial=$5 san=$6 eku=$7
	printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=%s\nsubjectAltName=%s\n' "$eku" "$san" >"$o.cnf"
	openssl req -new -key "$lkey" -subj /CN=localhost -out "$o.csr" >/dev/null 2>&1
	openssl x509 -req -in "$o.csr" -CA "$cacrt_" -CAkey "$cakey_" -set_serial "$serial" -days 30 \
		-extfile "$o.cnf" -out "$o" >/dev/null 2>&1
}

newkey() { openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1" >/dev/null 2>&1; }

# ---- Case 0: the mode probe under each stat flavor ----------------------------
# A GNU-like stat answers `stat -f` with a filesystem report and exit 0; a
# BSD-like one refuses -c; junk prints junk. The first two must still make the
# files, the last must refuse naming the keys directory.
for flavor in gnu bsd; do
	mk_stat_shim "$tmp/stat-$flavor" "$flavor"
	fresh "c1-$flavor"
	invoke env PATH="$tmp/stat-$flavor:$PATH" bash "$script"
	ok=1
	[[ $rc -eq 0 && -f $srvkey && -f $srvcrt ]] || ok=0
	result "the first run succeeds under a $flavor-like stat" $ok
done
mk_stat_shim "$tmp/stat-junk" junk
fresh c1-junk
invoke env PATH="$tmp/stat-junk:$PATH" bash "$script"
ok=0
[[ $rc -ne 0 && $out == *"$keys"* && ! -e $srvkey ]] && ok=1
result "an unreadable mode is refused naming the keys directory, before any key is made" $ok

# ---- Case 1: first run -------------------------------------------------------
fresh c1
invoke bash "$script"
ok=1
[[ $rc -eq 0 ]] || ok=0
for f in "$cakey" "$srvkey" "$cacrt" "$srvcrt"; do [[ -f $f ]] || ok=0; done
if ((ok)); then
	[[ $(mode "$cakey") == 600 && $(mode "$srvkey") == 600 ]] || ok=0
	verifies "$srvcrt" || ok=0
	ca_text=$(openssl x509 -in "$cacrt" -noout -text)
	srv_text=$(openssl x509 -in "$srvcrt" -noout -text)
	[[ $ca_text == *"Name Constraints: critical"* ]] || ok=0
	[[ $ca_text == *"DNS:localhost"* && $ca_text == *"IP:127.0.0.1/255.255.255.255"* ]] || ok=0
	[[ $ca_text == *"IP:0:0:0:0:0:0:0:1/FFFF:FFFF:FFFF:FFFF:FFFF:FFFF:FFFF:FFFF"* ]] || ok=0
	[[ $ca_text == *"Excluded:"*"DNS:.localhost"* ]] || ok=0
	[[ $ca_text == *"Basic Constraints: critical"*"CA:TRUE, pathlen:0"* ]] || ok=0
	[[ $ca_text == *"Key Usage: critical"*"Certificate Sign, CRL Sign"* ]] || ok=0
	[[ $ca_text == *"TLS Web Server Authentication"* ]] || ok=0
	[[ $srv_text == *"CA:FALSE"* && $srv_text == *"TLS Web Server Authentication"* ]] || ok=0
	[[ $srv_text != *"TLS Web Client Authentication"* && $srv_text != *"Code Signing"* ]] || ok=0
	[[ $srv_text == *"DNS:localhost"* && $srv_text == *"IP Address:127.0.0.1"* ]] || ok=0
	[[ $srv_text == *"IP Address:0:0:0:0:0:0:0:1"* ]] || ok=0
fi
result "first run creates keys and certificates that chain and carry the constraints" $ok

# ---- Case 2: second run ------------------------------------------------------
before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
invoke bash "$script"
after=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
ok=0; [[ $rc -eq 0 && $before == "$after" ]] && ok=1; result "second run leaves all four files unchanged" $ok

# ---- Case 2b: an unreadable certificate mode aborts, never re-issues ---------
# A stat that fails only for one certificate path: the run must abort naming
# that file, and both published certificates stay byte-identical.
for which in server ca; do
	if [[ $which == server ]]; then target=$srvcrt; else target=$cacrt; fi
	mkdir -p "$tmp/stat-fail-$which"
	cat >"$tmp/stat-fail-$which/stat" <<ST
#!/usr/bin/env bash
for a in "\$@"; do
	if [[ \$a == "$target" ]]; then echo "stat: simulated failure" >&2; exit 1; fi
done
PATH='$PATH'
exec stat "\$@"
ST
	chmod +x "$tmp/stat-fail-$which/stat"
	before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
	invoke env PATH="$tmp/stat-fail-$which:$PATH" bash "$script"
	after=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
	ok=0
	[[ $rc -ne 0 && $out == *"$target"* && $before == "$after" ]] && ok=1
	result "an unreadable $which certificate mode aborts naming the file; both certificates are unchanged" $ok
done

# ---- Case 3: server certificate deleted --------------------------------------
before=$(sums "$cakey" "$srvkey" "$cacrt")
rm -f "$srvcrt"
invoke bash "$script"
ok=1
[[ $rc -eq 0 && -f $srvcrt ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$cacrt") == "$before" ]] || ok=0
verifies "$srvcrt" || ok=0
result "deleted server.crt is re-issued from the same key; keys and CA stay" $ok

# ---- Case 4: CA certificate deleted ------------------------------------------
before=$(sums "$cakey" "$srvkey")
rm -f "$cacrt"
invoke bash "$script"
ok=1
[[ $rc -eq 0 && -f $cacrt ]] || ok=0
[[ $(sums "$cakey" "$srvkey") == "$before" ]] || ok=0
verifies "$srvcrt" || ok=0
result "deleted ca.crt is re-issued from the same key; both keys stay and the server certificate chains" $ok

# ---- Case 5: server certificate that expires within a day --------------------
# OpenSSL 4 refuses -days 0, so the shortest validity is one day
# (AGENTMESH_TLS_SERVER_DAYS=1), which -checkend 86400 treats as expiring. The
# one-second sleep keeps the check's clock past the certificate's start second.
fresh c5
AGENTMESH_TLS_SERVER_DAYS=1 invoke bash "$script"
ok=1
[[ $rc -eq 0 ]] || ok=0
short_srv=$(sums "$srvcrt")
keep=$(sums "$cakey" "$cacrt" "$srvkey")
sleep 1
invoke bash "$script"
[[ $rc -eq 0 && $(sums "$srvcrt") != "$short_srv" ]] || ok=0
[[ $(sums "$cakey" "$cacrt" "$srvkey") == "$keep" ]] || ok=0
openssl x509 -in "$srvcrt" -noout -checkend 86400 >/dev/null 2>&1 || ok=0
result "a server certificate expiring within a day is re-issued from the same key" $ok

# ---- Case 6: certificates the CA must not vouch for --------------------------
fresh c6
invoke bash "$script"
newkey "$base/leaf.key"
ok=1
leaf "$base/evil.crt" "$cacrt" "$cakey" "$base/leaf.key" 77 "DNS:localhost,DNS:evil.example" serverAuth || ok=0
if openssl verify -CAfile "$cacrt" "$base/evil.crt" >/dev/null 2>&1; then ok=0; fi
# A control: only the allowed names verify, so the failures here are the name
# constraints and the purpose and nothing else.
leaf "$base/good.crt" "$cacrt" "$cakey" "$base/leaf.key" 78 "DNS:localhost,IP:127.0.0.1,IP:::1" serverAuth || ok=0
openssl verify -CAfile "$cacrt" -purpose sslserver "$base/good.crt" >/dev/null 2>&1 || ok=0
# A subdomain of localhost is excluded.
leaf "$base/sub.crt" "$cacrt" "$cakey" "$base/leaf.key" 79 "DNS:a.localhost" serverAuth || ok=0
if openssl verify -CAfile "$cacrt" "$base/sub.crt" >/dev/null 2>&1; then ok=0; fi
# A client-authentication leaf is not a server certificate.
leaf "$base/client.crt" "$cacrt" "$cakey" "$base/leaf.key" 80 "DNS:localhost" clientAuth || ok=0
if openssl verify -CAfile "$cacrt" -purpose sslserver "$base/client.crt" >/dev/null 2>&1; then ok=0; fi
# A certificate issued by the server certificate's key.
leaf "$base/issued.crt" "$srvcrt" "$srvkey" "$base/leaf.key" 81 "DNS:localhost" serverAuth || ok=0
if openssl verify -CAfile "$cacrt" -untrusted "$srvcrt" "$base/issued.crt" >/dev/null 2>&1; then ok=0; fi
result "evil.example, a.localhost, a client-auth leaf and a cert issued by the server key all fail to verify" $ok

# ---- Case 7: a key file of mode 644 ------------------------------------------
fresh c7
invoke bash "$script"
ok=1
for k in "$srvkey" "$cakey"; do
	chmod 644 "$k" 2>/dev/null || { ok=0; break; }
	before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
	invoke bash "$script"
	[[ $rc -ne 0 && $out == *"$k"*644* ]] || ok=0
	[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$before" ]] || ok=0
	[[ ! -e $lock ]] || ok=0
	chmod 600 "$k"
done
result "a key of mode 644 fails naming the file and changes nothing" $ok

# ---- Case 8: two runs at once ------------------------------------------------
fresh c8
AGENTMESH_TLS_HOLD_SECONDS=4 bash "$script" >"$base/first.out" 2>&1 &
first=$!
ok=1
waited=0
until [[ -d $lock ]]; do
	sleep 0.2
	waited=$((waited + 1))
	if ((waited > 100)); then ok=0; break; fi
done
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$lock"* ]] || ok=0
set +e
wait "$first"
first_rc=$?
set -e
[[ $first_rc -eq 0 ]] || ok=0
for f in "$cakey" "$srvkey" "$cacrt" "$srvcrt"; do [[ -f $f ]] || ok=0; done
[[ ! -e $lock ]] || ok=0
result "a second run at once fails naming the lock directory and the first completes" $ok

# ---- Case 9: two checkouts sharing one keys directory -------------------------
fresh c9
invoke bash "$script"
a_crt=$cacrt a_srv=$srvcrt
keep=$(sums "$cakey" "$srvkey" "$a_crt" "$a_srv")
keys_before=$(sums "$cakey" "$srvkey")
mkdir "$base/localB"
AGENTMESH_LOCAL_DIR=$base/localB invoke bash "$script"
ok=1
[[ $rc -eq 0 ]] || ok=0
[[ $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$a_crt" "$a_srv") == "$keep" ]] || ok=0
b_crt=$base/localB/tls/ca.crt b_srv=$base/localB/tls/server.crt
openssl verify -CAfile "$a_crt" "$a_srv" >/dev/null 2>&1 || ok=0
openssl verify -CAfile "$b_crt" "$a_srv" >/dev/null 2>&1 || ok=0
openssl verify -CAfile "$a_crt" "$b_srv" >/dev/null 2>&1 || ok=0
openssl verify -CAfile "$b_crt" "$b_srv" >/dev/null 2>&1 || ok=0
result "a second checkout keeps the keys and the first checkout's certificates; each chains to the other" $ok

# ---- Case 10: an unconstrained CA certificate planted as ca.crt ---------------
fresh c10
invoke bash "$script"
keys_before=$(sums "$cakey" "$srvkey")
openssl req -x509 -new -key "$cakey" -subj "/CN=agentmesh local development CA" -days 30 \
	-addext "basicConstraints=critical,CA:TRUE,pathlen:0" -addext "keyUsage=critical,keyCertSign,cRLSign" \
	-out "$cacrt" >/dev/null 2>&1
invoke bash "$script"
ok=1
[[ $rc -eq 0 ]] || ok=0
[[ $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
[[ $(openssl x509 -in "$cacrt" -noout -text) == *"Name Constraints: critical"* ]] || ok=0
verifies "$srvcrt" || ok=0
result "an unconstrained CA certificate is re-issued with the profile; the keys stay" $ok

# ---- Case 11: leaf certificates outside the profile ---------------------------
fresh c11
invoke bash "$script"
keys_before=$(sums "$cakey" "$srvkey")
ok=1
for variant in san eku; do
	if [[ $variant == san ]]; then
		leaf "$srvcrt" "$cacrt" "$cakey" "$srvkey" 90 "DNS:localhost,IP:127.0.0.1" serverAuth || ok=0
	else
		leaf "$srvcrt" "$cacrt" "$cakey" "$srvkey" 91 "DNS:localhost,IP:127.0.0.1,IP:::1" serverAuth,clientAuth || ok=0
	fi
	planted=$(sums "$srvcrt")
	invoke bash "$script"
	[[ $rc -eq 0 && $(sums "$srvcrt") != "$planted" ]] || ok=0
	[[ $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
	srv_text=$(openssl x509 -in "$srvcrt" -noout -text)
	[[ $srv_text == *"IP Address:0:0:0:0:0:0:0:1"* && $srv_text != *"TLS Web Client Authentication"* ]] || ok=0
	verifies "$srvcrt" || ok=0
done
result "a leaf missing a SAN or with an extra EKU is re-issued from the same key" $ok

# ---- Case 12: self-test settings refused without the switch -------------------
fresh c12
ok=1
for setting in AGENTMESH_KEYS_DIR=$keys AGENTMESH_LOCAL_DIR=$loc AGENTMESH_TLS_SERVER_DAYS=5 AGENTMESH_TLS_HOLD_SECONDS=1; do
	name=${setting%%=*}
	invoke env -u AGENTMESH_KEYS_SELFTEST -u AGENTMESH_KEYS_DIR -u AGENTMESH_LOCAL_DIR HOME="$base/nohome" "$setting" bash "$script"
	[[ $rc -ne 0 && $out == *"$name"* ]] || ok=0
done
for v in 0 2 yes; do
	invoke env AGENTMESH_KEYS_SELFTEST=$v HOME="$base/nohome" bash "$script"
	[[ $rc -ne 0 && $out == *"AGENTMESH_KEYS_SELFTEST"* ]] || ok=0
done
invoke env -u AGENTMESH_KEYS_DIR AGENTMESH_KEYS_SELFTEST=1 HOME="$base/nohome" bash "$script"
[[ $rc -ne 0 && $out == *"AGENTMESH_KEYS_DIR"* ]] || ok=0
[[ -z $(ls -A "$keys") && ! -e $loc/tls ]] || ok=0
result "self-test settings without the switch, and switch values other than 1, are refused naming the item" $ok

# ---- Case 13: bad DAYS and HOLD values ----------------------------------------
fresh c13
ok=1
for v in 0 401 abc "1 2" -3 ""; do
	[[ -n $v ]] || continue
	AGENTMESH_TLS_SERVER_DAYS=$v invoke bash "$script"
	[[ $rc -ne 0 && $out == *"AGENTMESH_TLS_SERVER_DAYS"* ]] || ok=0
done
for v in 61 -1 x 100; do
	AGENTMESH_TLS_HOLD_SECONDS=$v invoke bash "$script"
	[[ $rc -ne 0 && $out == *"AGENTMESH_TLS_HOLD_SECONDS"* ]] || ok=0
done
[[ -z $(ls -A "$keys") ]] || ok=0
result "bad AGENTMESH_TLS_SERVER_DAYS and AGENTMESH_TLS_HOLD_SECONDS values are refused naming the setting" $ok

# ---- Case 14: a key that is not usable is refused, never replaced -----------
fresh c14
invoke bash "$script"
ok=1
printf 'junk\n' >"$srvkey"
chmod 600 "$srvkey"
junk_before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$srvkey"* && $out == *"remove it"* ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$junk_before" ]] || ok=0
fresh c14b
invoke bash "$script"
printf 'junk\n' >"$cakey"
chmod 600 "$cakey"
junk_before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$cakey"* && $out == *"remove both keys"* ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$junk_before" ]] || ok=0
# A valid key of another curve is not usable either.
fresh c14c
invoke bash "$script"
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384 -out "$srvkey" >/dev/null 2>&1
chmod 600 "$srvkey"
junk_before=$(sums "$srvkey")
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$srvkey"* && $(sums "$srvkey") == "$junk_before" ]] || ok=0
result "a garbage or non-P-256 key is refused naming the file and the fix, and nothing changes" $ok

# ---- Case 15: an orphan server key, and equal keys, are refused ---------------
fresh c15
newkey "$srvkey"
chmod 600 "$srvkey"
planted=$(sums "$srvkey")
invoke bash "$script"
ok=1
[[ $rc -ne 0 && $out == *"$srvkey"* && $out == *"$cakey"* && $out == *"remove the server key too"* ]] || ok=0
[[ $(sums "$srvkey") == "$planted" && ! -e $cakey && ! -e $cacrt ]] || ok=0
fresh c15b
invoke bash "$script"
cp "$cakey" "$srvkey"
chmod 600 "$srvkey"
before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$srvkey"* && $out == *"$cakey"* && $out == *"same key"* && $out == *"rotating the CA"* && $out == *"reinstall ca.crt"* ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$before" ]] || ok=0
# The same key with its public point stored compressed is the same key.
openssl ec -in "$cakey" -conv_form compressed -out "$srvkey" >/dev/null 2>&1
chmod 600 "$srvkey"
before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
invoke bash "$script"
[[ $rc -ne 0 && $out == *"same key"* ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$before" ]] || ok=0
result "an orphan server key and equal keys are refused naming both files; nothing changes" $ok

# ---- Case 15c: an encrypted P-256 key is refused without a prompt -------------
fresh c15c
invoke bash "$script"
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -aes256 -pass pass:selftest-only -out "$srvkey" >/dev/null 2>&1
chmod 600 "$srvkey"
before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
invoke perl -e 'alarm 30; exec @ARGV' bash "$script" </dev/null
ok=1
[[ $rc -ne 0 && $rc -ne 142 && $out == *"$srvkey"* ]] || ok=0
[[ $out != *"Enter"* && $out != *"pass phrase"* ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$before" ]] || ok=0
cp "$srvkey" "$base/enc.key"
rm -f "$srvkey"
cp "$cakey" "$base/ca.good"
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -aes256 -pass pass:selftest-only -out "$cakey" >/dev/null 2>&1
chmod 600 "$cakey"
before=$(sums "$cakey")
invoke perl -e 'alarm 30; exec @ARGV' bash "$script" </dev/null
[[ $rc -ne 0 && $rc -ne 142 && $out == *"$cakey"* && $(sums "$cakey") == "$before" && ! -e $srvkey ]] || ok=0
# An empty passphrase (PKCS#8), and the legacy Proc-Type form (OpenSSL 4 will not write that one with an empty passphrase).
cp "$base/ca.good" "$cakey"
rm -f "$srvkey"
for form in pkcs8 legacy; do
	if [[ $form == pkcs8 ]]; then
		openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -aes256 -pass pass: -out "$base/empty.key" >/dev/null 2>&1
	else
		openssl ec -in "$base/ca.good" -aes256 -passout pass:selftest-only -out "$base/empty.key" >/dev/null 2>&1
	fi
	for target in "$srvkey" "$cakey"; do
		cp "$base/ca.good" "$cakey"
		rm -f "$srvkey"
		if [[ $target == "$srvkey" ]]; then newkey "$srvkey"; fi
		cp "$base/empty.key" "$target"
		chmod 600 "$target"
		before=$(sums "$target")
		invoke perl -e 'alarm 30; exec @ARGV' bash "$script" </dev/null
		[[ $rc -ne 0 && $rc -ne 142 && $out == *"$target"* && $out == *"is not an unencrypted P-256"* && $(sums "$target") == "$before" ]] || ok=0
	done
done
result "an encrypted key (any passphrase, even empty; either PEM form) is refused naming the file, without a prompt or a hang, and is unchanged" $ok

# ---- Case 15e: key files that are not a single plain PEM key -----------------
fresh c15e
invoke bash "$script"
cp "$srvkey" "$base/srv.good"
cp "$cacrt" "$base/ca.good.crt"
cp "$srvcrt" "$base/srv.good.crt"
printf '\357\273\277' >"$base/bom.key"
cat "$base/srv.good" >>"$base/bom.key"
openssl pkcs8 -topk8 -in "$base/srv.good" -outform DER -passout pass:selftest-only -out "$base/enc.der" >/dev/null 2>&1
openssl pkey -in "$base/srv.good" -outform DER -out "$base/plain.der" >/dev/null 2>&1
openssl pkcs12 -export -inkey "$cakey" -in "$base/ca.good.crt" -passout pass: -out "$base/empty.p12" >/dev/null 2>&1
{ cat "$base/srv.good"; cat "$base/srv.good"; } >"$base/two.key"
{ printf 'leading text\n'; cat "$base/srv.good"; } >"$base/lead.key"
{ cat "$base/srv.good"; printf 'trailing text\n'; } >"$base/trail.key"
ok=1
for form in bom.key enc.der plain.der empty.p12 two.key lead.key trail.key; do
	for variant in with-crt no-crt; do
		cp "$base/srv.good.crt" "$srvcrt"
		if [[ $variant == no-crt ]]; then rm -f "$srvcrt"; fi
		cp "$base/$form" "$srvkey"
		chmod 600 "$srvkey"
		before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
		start=$SECONDS
		invoke perl -e 'alarm 30; exec @ARGV' bash "$script" </dev/null
		[[ $rc -ne 0 && $rc -ne 142 && $out == *"$srvkey"* && $out == *"is not an unencrypted P-256"* ]] || { ok=0; echo "  (form $form $variant: exit $rc)"; }
		[[ $out != *"pass phrase"* && $out != *"Enter "* && $((SECONDS - start)) -lt 20 ]] || ok=0
		[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$before" ]] || ok=0
	done
done
result "a DER, BOM-prefixed, PKCS#12 or otherwise not-single-PEM key is refused naming the file, without a prompt, and is unchanged" $ok

# ---- Case 15d: an interrupted run that left only the CA key ------------------
fresh c15d
invoke bash "$script"
ca_keep=$(sums "$cakey")
rm -f "$srvkey" "$srvcrt"
invoke bash "$script"
ok=1
[[ $rc -eq 0 && -f $srvkey && -f $srvcrt ]] || ok=0
[[ $(sums "$cakey") == "$ca_keep" && $(mode "$srvkey") == 600 ]] || ok=0
verifies "$srvcrt" || ok=0
result "a CA key with no server key (an interrupted run) gets a new server key and certificate" $ok

# ---- Case 16: garbage or empty certificates -----------------------------------
fresh c16
invoke bash "$script"
keys_before=$(sums "$cakey" "$srvkey")
printf 'not a certificate\n' >"$srvcrt"
: >"$cacrt"
invoke bash "$script"
ok=1
[[ $rc -eq 0 ]] || ok=0
[[ $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
verifies "$srvcrt" || ok=0
printf 'not a certificate\n' >"$cacrt"
invoke bash "$script"
[[ $rc -eq 0 && $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
verifies "$srvcrt" || ok=0
result "a garbage server.crt and an empty or garbage ca.crt are re-issued from the keys" $ok

# ---- Case 17: no lock and no scratch left behind ------------------------------
fresh c17
ok=1
leftovers() {
	[[ ! -e $lock ]] || return 1
	[[ -z $(find "$keys" -maxdepth 1 -name '.local-tls.*' 2>/dev/null) ]] || return 1
	[[ -z $(find "$loc/tls" -maxdepth 1 -name '.*' ! -name . ! -name .. 2>/dev/null) ]] || return 1
}
invoke bash "$script"
[[ $rc -eq 0 ]] || ok=0
leftovers || ok=0
[[ $(find "$keys" -maxdepth 1 -type f | wc -l | tr -d ' ') == 2 ]] || ok=0
chmod 644 "$srvkey"
invoke bash "$script"
[[ $rc -ne 0 ]] || ok=0
leftovers || ok=0
chmod 600 "$srvkey"
result "no lock, scratch directory or temporary file is left after a successful or a failing run" $ok

# ---- Case 18: a pre-existing lock ---------------------------------------------
fresh c18
mkdir "$lock"
invoke bash "$script"
ok=1
[[ $rc -ne 0 && $out == *"$lock"* ]] || ok=0
[[ -d $lock ]] || ok=0
[[ -z $(find "$keys" -maxdepth 1 -type f) && ! -e $cacrt ]] || ok=0
rmdir "$lock"
invoke bash "$script"
[[ $rc -eq 0 ]] || ok=0
result "a pre-existing lock refuses the run naming it, is left in place, and removing it lets the next run pass" $ok

# ---- Case 19: unsafe destinations ---------------------------------------------
fresh c19
ok=1
mkdir -p "$loc/tls"
mkdir "$cacrt"
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$cacrt"* ]] || ok=0
[[ -z $(find "$keys" -maxdepth 1 -type f) ]] || ok=0
rm -rf "$cacrt"
printf 'victim\n' >"$base/victim"
ln -s "$base/victim" "$srvcrt"
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$srvcrt"* ]] || ok=0
[[ $(cat "$base/victim") == victim && -z $(find "$keys" -maxdepth 1 -type f) ]] || ok=0
rm -f "$srvcrt"
ln -s "$base/victim" "$srvkey"
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$srvkey"* && $(cat "$base/victim") == victim ]] || ok=0
rm -f "$srvkey"
result "a directory or symlink at a destination is refused naming it before any key is made" $ok

# ---- Case 20: symlinks planted at temporary names -----------------------------
fresh c20
ok=1
mkdir -p "$loc/tls"
printf 'victim\n' >"$base/victim"
for n in ca.crt.tmp ca.crt.tmp.1 .ca.crt.tmp .ca.crt.tmp.1 server.crt.tmp .server.crt.tmp .ca.crt.XXXXXX; do
	ln -s "$base/victim" "$loc/tls/$n"
done
invoke bash "$script"
[[ $rc -eq 0 && $(cat "$base/victim") == victim ]] || ok=0
verifies "$srvcrt" || ok=0
result "symlinks planted at temporary-looking names are never followed" $ok

# ---- Case 21: a group- or world-writable certificate directory ----------------
fresh c21
mkdir -p "$loc/tls"
chmod 777 "$loc/tls"
invoke bash "$script"
ok=1
[[ $rc -ne 0 && $out == *"$loc/tls"* ]] || ok=0
[[ -z $(find "$keys" -maxdepth 1 -type f) ]] || ok=0
chmod 770 "$loc/tls"
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$loc/tls"* ]] || ok=0
chmod 755 "$loc/tls"
invoke bash "$script"
[[ $rc -eq 0 ]] || ok=0
result "a certificate directory writable by group or others is refused naming it" $ok

# ---- Case 22: a killed run's lock is refused, then removed by hand -------------
fresh c22
mkdir -m 700 "$lock"
mkdir -m 700 "$lock/work"
printf 'leftover\n' >"$lock/work/ca.key"
invoke bash "$script"
ok=1
[[ $rc -ne 0 && $out == *"$lock"* && $out == *"remove that directory"* ]] || ok=0
[[ -f $lock/work/ca.key && ! -e $cakey ]] || ok=0
rm -rf "$lock"
invoke bash "$script"
[[ $rc -eq 0 && ! -e $lock ]] || ok=0
verifies "$srvcrt" || ok=0
openssl pkey -in "$cakey" -noout >/dev/null 2>&1 && openssl pkey -in "$srvkey" -noout >/dev/null 2>&1 || ok=0
result "a killed run's lock is refused naming it; after it is removed a run succeeds" $ok

# ---- Case 22b: nothing is swept: look-alike entries are left alone -------------
fresh c22b
ok=1
mkdir "$keys/.local-tls.backup"
printf 'mine\n' >"$keys/.local-tls.backup/f"
mkdir -m 700 "$keys/.local-tls.Old123"
printf 'old\n' >"$keys/.local-tls.Old123/f"
printf 'victim\n' >"$base/victim"
ln -s "$base" "$keys/.local-tls.Link12"
mkdir -p "$loc/tls"
printf 'keep\n' >"$loc/tls/.server.crt.keep"
printf 'old\n' >"$loc/tls/.ca.crt.Old123"
invoke bash "$script"
[[ $rc -eq 0 ]] || ok=0
[[ $(cat "$keys/.local-tls.backup/f") == mine && $(cat "$keys/.local-tls.Old123/f") == old ]] || ok=0
[[ -L $keys/.local-tls.Link12 && $(cat "$base/victim") == victim ]] || ok=0
[[ $(cat "$loc/tls/.server.crt.keep") == keep && $(cat "$loc/tls/.ca.crt.Old123") == old ]] || ok=0
[[ ! -e $lock ]] || ok=0
result "look-alike scratch and temporary entries are never swept; no scratch is left behind" $ok

# ---- Case 22c: an equal-key check that cannot convert a key dies naming it ----
fresh c22c
invoke bash "$script"
mkdir "$base/fakebin"
# shellcheck disable=SC2016 # the fake script expands its own variables
printf '#!/usr/bin/env bash\nif [[ ${1:-} == ec ]]; then exit 1; fi\nexec "%s" "$@"\n' "$real_openssl" >"$base/fakebin/openssl"
chmod +x "$base/fakebin/openssl"
before=$(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt")
PATH=$base/fakebin:$PATH invoke bash "$script"
ok=1
[[ $rc -ne 0 && $out == *"$cakey"* && $out == *"unreadable"* && $out != *"same key"* ]] || ok=0
[[ $(sums "$cakey" "$srvkey" "$cacrt" "$srvcrt") == "$before" && ! -e $lock ]] || ok=0
result "an equal-key check that cannot convert a key dies naming the key as unreadable" $ok

# ---- Case 24: public files that hold more than one certificate ---------------
fresh c24
invoke bash "$script"
keys_before=$(sums "$cakey" "$srvkey")
newkey "$base/extra.key"
ok=1
cp "$cacrt" "$base/ca.single"
cat "$base/ca.single" >>"$cacrt"
invoke bash "$script"
[[ $rc -eq 0 && $(count '-----BEGIN' "$cacrt") == 1 ]] || ok=0
[[ $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
cat "$base/extra.key" >>"$srvcrt"
invoke bash "$script"
[[ $rc -eq 0 && $(count '-----BEGIN' "$srvcrt") == 1 && $(count 'PRIVATE KEY' "$srvcrt") == 0 ]] || ok=0
printf 'trailing words\n' >>"$srvcrt"
invoke bash "$script"
[[ $rc -eq 0 && $(count 'trailing' "$srvcrt") == 0 ]] || ok=0
verifies "$srvcrt" || ok=0
result "a ca.crt with a second certificate, and a server.crt with a key block or trailing text, are re-issued as one certificate" $ok

# ---- Case 25: loose permissions on public files and on the local directory ----
fresh c25
invoke bash "$script"
keys_before=$(sums "$cakey" "$srvkey")
ok=1
chmod 664 "$cacrt"
before=$(sums "$cacrt")
invoke bash "$script"
[[ $rc -eq 0 && $(mode "$cacrt") == 644 && $(sums "$cacrt") != "$before" ]] || ok=0
chmod 666 "$srvcrt"
before=$(sums "$srvcrt")
invoke bash "$script"
[[ $rc -eq 0 && $(mode "$srvcrt") == 644 && $(sums "$srvcrt") != "$before" ]] || ok=0
[[ $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
verifies "$srvcrt" || ok=0
chmod g+w "$loc"
invoke bash "$script"
[[ $rc -ne 0 && $out == *"$loc"* ]] || ok=0
chmod g-w "$loc"
invoke bash "$script"
[[ $rc -eq 0 ]] || ok=0
result "a group- or world-writable certificate is re-issued at 0644; a group-writable local directory is refused" $ok

# ---- Case 26: extra extensions, weaker CA profiles and a bad CA signature -----
fresh c26
invoke bash "$script"
keys_before=$(sums "$cakey" "$srvkey")
ok=1
# A server certificate with an extra extension and otherwise the exact profile.
printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nsubjectAltName=DNS:localhost,IP:127.0.0.1,IP:::1\nnsComment=extra\n' >"$base/x.cnf"
openssl req -new -key "$srvkey" -subj /CN=localhost -out "$base/x.csr" >/dev/null 2>&1
openssl x509 -req -in "$base/x.csr" -CA "$cacrt" -CAkey "$cakey" -set_serial 95 -days 30 -extfile "$base/x.cnf" -out "$srvcrt" >/dev/null 2>&1
planted=$(sums "$srvcrt")
invoke bash "$script"
[[ $rc -eq 0 && $(sums "$srvcrt") != "$planted" && $(openssl x509 -in "$srvcrt" -noout -text) != *"extra"* ]] || ok=0
# CA certificates with a non-critical name constraint, and without the excluded subtree.
nc_ok="permitted;DNS:localhost,permitted;IP:127.0.0.1/255.255.255.255,permitted;IP:::1/ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"
for variant in noncritical noexcluded; do
	if [[ $variant == noncritical ]]; then nc="$nc_ok,excluded;DNS:.localhost"; else nc="critical,$nc_ok"; fi
	printf '[req]\ndistinguished_name=dn\nx509_extensions=ext\nprompt=no\n[dn]\nCN=agentmesh local development CA\n[ext]\nbasicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\nextendedKeyUsage=serverAuth\nsubjectKeyIdentifier=hash\nnameConstraints=%s\n' "$nc" >"$base/ca-$variant.cnf"
	openssl req -x509 -new -key "$cakey" -config "$base/ca-$variant.cnf" -days 30 -out "$cacrt" >/dev/null 2>&1
	planted=$(sums "$cacrt")
	invoke bash "$script"
	[[ $rc -eq 0 && $(sums "$cacrt") != "$planted" ]] || ok=0
	[[ $(openssl x509 -in "$cacrt" -noout -text) == *"Name Constraints: critical"*"Excluded:"*"DNS:.localhost"* ]] || ok=0
	verifies "$srvcrt" || ok=0
done
# A ca.crt whose signature bytes are damaged but which still parses.
perl -e 'open(F, "<", $ARGV[0]) or die; my @l = <F>; close F;
	for (my $i = $#l; $i >= 0; $i--) {
		if ($l[$i] =~ /^[A-Za-z0-9+\/]{64}\n$/) { substr($l[$i], 20, 1) = (substr($l[$i], 20, 1) eq "B") ? "C" : "B"; last; }
	}
	open(F, ">", $ARGV[0]) or die; print F @l; close F;' "$cacrt"
if openssl x509 -in "$cacrt" -noout >/dev/null 2>&1 && ! openssl verify -check_ss_sig -CAfile "$cacrt" "$cacrt" >/dev/null 2>&1; then
	damaged=$(sums "$cacrt")
	invoke bash "$script"
	[[ $rc -eq 0 && $(sums "$cacrt") != "$damaged" ]] || ok=0
	openssl verify -check_ss_sig -CAfile "$cacrt" "$cacrt" >/dev/null 2>&1 || ok=0
else
	ok=0
fi
[[ $(sums "$cakey" "$srvkey") == "$keys_before" ]] || ok=0
result "an extra extension, a non-critical or incomplete name constraint and a damaged CA signature each force a re-issue" $ok

# ---- Case 27: a lock directory that cannot be made for another reason ---------
fresh c27
mkdir "$base/fakebin"
# shellcheck disable=SC2016 # the fake script expands its own variables
printf '#!/usr/bin/env bash\nfor a in "$@"; do if [[ $a == *.agentmesh-dev-tls.lock ]]; then echo "mkdir: $a: No space left on device" >&2; exit 1; fi; done\nexec /bin/mkdir "$@"\n' >"$base/fakebin/mkdir"
chmod +x "$base/fakebin/mkdir"
PATH=$base/fakebin:$PATH invoke bash "$script"
ok=1
[[ $rc -ne 0 && $out == *"could not create the lock"* && $out == *"$lock"* && $out != *"another run holds"* ]] || ok=0
[[ ! -e $cakey ]] || ok=0
result "a lock directory that cannot be made says so instead of blaming another run" $ok

# ---- Case 23: a failing openssl rand stops the run ----------------------------
fresh c23
mkdir "$base/fakebin"
# shellcheck disable=SC2016 # the fake script expands its own variables
printf '#!/usr/bin/env bash\nif [[ ${1:-} == rand ]]; then echo "fake rand failure" >&2; exit 1; fi\nexec "%s" "$@"\n' "$real_openssl" >"$base/fakebin/openssl"
chmod +x "$base/fakebin/openssl"
PATH=$base/fakebin:$PATH invoke bash "$script"
ok=1
[[ $rc -ne 0 && $out == *"rand"* ]] || ok=0
[[ -z $(find "$keys" -maxdepth 1 -type f) && ! -e $cacrt && ! -e $lock ]] || ok=0
[[ -z $(find "$keys" -maxdepth 1 -name '.local-tls.*') ]] || ok=0
result "a failing openssl rand stops the run, shows the openssl error and publishes nothing" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
