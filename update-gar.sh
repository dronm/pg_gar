#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")"

if [[ ! -r .env ]]; then
	printf 'Cannot read .env next to pg-gar.\n' >&2
	exit 1
fi

database_url=
while IFS= read -r line || [[ -n "$line" ]]; do
	line=${line%$'\r'}
	case "$line" in
		DATABASE_URL=*) database_url=${line#DATABASE_URL=} ;;
	esac
done < .env

case "$database_url" in
	\"*\") database_url=${database_url:1:-1} ;;
	\'*\') database_url=${database_url:1:-1} ;;
esac

if [[ -z "$database_url" ]]; then
	printf 'Set DATABASE_URL in .env.\n' >&2
	exit 1
fi

export DATABASE_URL="$database_url"
exec ./pg-gar update "$@"
