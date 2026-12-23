#!/usr/bin/env bash
# Scrubs and checks recorded CATS reports before they are staged.
#
#   scripts/cats-scrub.sh scrub IN_DIR OUT_DIR
#   scripts/cats-scrub.sh check DIR
#
# A CATS report holds request and response bodies and headers, so a raw one
# can hold the bearer token of the run, the secrets and tokens of the
# operations CATS fuzzed (registerClient, createIdentity, openSession), a
# client assertion, this machine's host name and absolute home paths. The kinds
# (a value of each):
#   amtok amsec amenr amreg amres   a value with that prefix
#   client_assertion                a client_assertion member or form value
#   jws                             a compact JWS (it begins eyJ)
#   bearer                          "Bearer " followed by a value
#   authorization                   an Authorization header value
#   home                            a path under /Users/ or /home/
#   host                            this machine's host name
#
# scrub copies every file under IN_DIR to OUT_DIR (which must not exist; mode
# 700) with each value of those kinds replaced by REDACTED (a path by /HOME, the
# host name by HOST). It takes .json, .txt, .yaml and .log files only: any other
# file is an error, so nothing unscrubbed is copied. check reads every file
# under DIR, prints "cats-scrub: FILE:LINE: KIND" for each hit (never the value)
# and exits 1 when there is one; exit 0 when the tree is clean. Exit 2 is a
# refused command line.
#
# The host check compares this machine's host name only: the recorder runs scrub
# on the machine that ran CATS; check on another machine cannot see its name.
#
# State: scrub writes OUT_DIR only; a second run refuses the existing directory
# (remove it first), and a run that failed midway leaves OUT_DIR, which the
# next run also refuses, so nothing partial is taken for a result by mistake.
# check is read-only.
set -euo pipefail

usage() {
	echo "usage: cats-scrub.sh scrub IN_DIR OUT_DIR | cats-scrub.sh check DIR" >&2
	exit 2
}

die() {
	echo "cats-scrub: $*" >&2
	exit 1
}

command -v perl >/dev/null 2>&1 || die "perl: not found on PATH"
[[ $# -ge 1 ]] || usage
mode=$1
shift
case $mode in
scrub) [[ $# -eq 2 ]] || usage ;;
check) [[ $# -eq 1 ]] || usage ;;
*) usage ;;
esac

in=$1
[[ -d $in && ! -L $in ]] || die "$in is not a directory"

host=$(hostname 2>/dev/null || true)
short=$(hostname -s 2>/dev/null || true)
export CATS_SCRUB_HOSTS="$host
$short"

if [[ $mode == scrub ]]; then
	out=$2
	[[ ! -e $out && ! -L $out ]] || die "$out exists; remove it first"
	while IFS= read -r f; do
		case $f in
		*.json | *.txt | *.yaml | *.log) ;;
		*) die "unsupported file type, nothing copied: ${f#"$in"/}" ;;
		esac
	done < <(find "$in" -type f)
	mkdir -m 700 "$out"
fi

exec perl -e '
use strict; use warnings;
my ($mode, $in, $out) = @ARGV;
my @hosts = grep { length($_) >= 4 && lc($_) ne "localhost" } split /\n/, ($ENV{CATS_SCRUB_HOSTS} // "");
my %seen; @hosts = grep { !$seen{lc $_}++ } @hosts;

# Each rule: kind, a pattern that finds a value, and its replacement. check
# uses the pattern alone; scrub applies the replacement. REDACTED is the
# replacement and is never itself a hit.
my @rules = (
	[amtok => qr/am(?:tok)_[A-Za-z0-9_-]+/, "REDACTED"],
	[amsec => qr/am(?:sec)_[A-Za-z0-9_-]+/, "REDACTED"],
	[amenr => qr/am(?:enr)_[A-Za-z0-9_-]+/, "REDACTED"],
	[amreg => qr/am(?:reg)_[A-Za-z0-9_-]+/, "REDACTED"],
	[amres => qr/am(?:res)_[A-Za-z0-9_-]+/, "REDACTED"],
	[jws => qr/eyJ[A-Za-z0-9_.-]*/, "REDACTED"],
);
# Rules with a kept prefix: the value is group 2, the prefix group 1.
my @keep = (
	[client_assertion => qr/(client_assertion\\?"?\s*[:=]\s*\\?"?)(?!REDACTED)([^"&\s,}\\]+)/i],
	[authorization => qr/(Authorization\\?"?\s*[:=]\s*\\?"?)(?!REDACTED)([^"\s\\][^"\\\r\n]*)/i],
	[authorization => qr/("key"\s*:\s*"Authorization"\s*,\s*"value"\s*:\s*")(?!REDACTED)([^"]+)/i],
);
my $bearer = qr/\b(?:Bearer|Basic)\s+(?!REDACTED)[^\s"\\,;}]+/;
my $home = qr{/(?:Users|home)/[A-Za-z0-9_.-]+};

# Whole-file text: a pretty-printed JSON header pair spans lines.
sub scrub_text {
	my ($t) = @_;
	for my $r (@rules) { $t =~ s/$r->[1]/$r->[2]/g; }
	for my $r (@keep) { $t =~ s/$r->[1]/$1REDACTED/g; }
	$t =~ s/$bearer/REDACTED/g;
	$t =~ s/$home/\/HOME/g;
	for my $h (@hosts) { $t =~ s/\Q$h\E/HOST/gi; }
	return $t;
}

# (kind, line) of every hit in a text, one per kind and line.
sub hits_in_text {
	my ($t) = @_;
	my (%seen, @out);
	my $add = sub {
		my ($kind, $re) = @_;
		while ($t =~ /$re/g) {
			my $line = 1 + (substr($t, 0, $-[0]) =~ tr/\n//);
			push @out, [$kind, $line] unless $seen{"$kind:$line"}++;
		}
	};
	$add->($_->[0], $_->[1]) for @rules;
	$add->($_->[0], $_->[1]) for @keep;
	$add->("bearer", $bearer);
	$add->("home", $home);
	$add->("host", qr/\Q$_\E/i) for @hosts;
	return sort { $a->[1] <=> $b->[1] || $a->[0] cmp $b->[0] } @out;
}

sub files_under {
	my ($d) = @_;
	my @f;
	opendir(my $dh, $d) or die "cats-scrub: cannot read $d: $!\n";
	for my $e (sort grep { $_ ne "." && $_ ne ".." } readdir $dh) {
		my $p = "$d/$e";
		if (-l $p) { die "cats-scrub: $p is a symlink\n"; }
		elsif (-d $p) { push @f, files_under($p); }
		elsif (-f $p) { push @f, $p; }
	}
	closedir $dh;
	return @f;
}

my @files = files_under($in);
sub slurp {
	my ($f) = @_;
	open(my $fh, "<", $f) or die "cats-scrub: cannot read $f: $!\n";
	local $/;
	my $t = <$fh>;
	close $fh;
	return defined $t ? $t : "";
}
if ($mode eq "check") {
	my $bad = 0;
	for my $f (@files) {
		my $rel = substr($f, length($in) + 1);
		for my $h (hits_in_text(slurp($f))) {
			print "cats-scrub: $rel:$h->[1]: $h->[0]\n";
			$bad++;
		}
	}
	exit($bad ? 1 : 0);
}
for my $f (@files) {
	my $rel = substr($f, length($in) + 1);
	my $dest = "$out/$rel";
	(my $dd = $dest) =~ s{/[^/]*$}{};
	system("mkdir", "-p", "-m", "700", $dd) == 0 or die "cats-scrub: cannot create $dd\n";
	open(my $oh, ">", $dest) or die "cats-scrub: cannot write $dest: $!\n";
	print $oh scrub_text(slurp($f));
	close $oh;
	chmod 0600, $dest;
}
exit 0;
' -- "$mode" "$in" "${out:-}"
