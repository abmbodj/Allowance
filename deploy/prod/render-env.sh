#!/bin/sh
# render-env.sh writes gateway.env and caddy.env next to itself from the SSM parameters
# under /allowance/prod/. DOMAIN goes to Caddy and every other parameter to the gateway,
# each named by its last path segment. Both files are complete before they replace the
# old ones, so a failed read leaves the last good files in place.
set -eu
cd "$(dirname "$0")"
prefix=/allowance/prod/
umask 077
trap 'rm -f params.tmp gateway.env.tmp caddy.env.tmp' EXIT

aws ssm get-parameters-by-path --path "$prefix" --with-decryption \
	--query 'Parameters[].[Name,Value]' --output text >params.tmp
: >gateway.env.tmp
: >caddy.env.tmp
tab=$(printf '\t')
while IFS=$tab read -r name value; do
	case $name in "$prefix"*) key=${name#"$prefix"} ;; *) key= ;; esac
	case $key in
	"" | [!A-Z]* | *[!A-Z0-9_]*)
		# Never echo the line: it can be part of a secret value.
		echo "render-env: a parameter under $prefix is not named like an env var, or its value is not one line" >&2
		exit 1
		;;
	DOMAIN) printf 'DOMAIN=%s\n' "$value" >>caddy.env.tmp ;;
	*) printf '%s=%s\n' "$key" "$value" >>gateway.env.tmp ;;
	esac
done <params.tmp
[ -s caddy.env.tmp ] || { echo "render-env: ${prefix}DOMAIN is missing" >&2 && exit 1; }
mv gateway.env.tmp gateway.env
mv caddy.env.tmp caddy.env
