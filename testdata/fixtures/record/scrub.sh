#!/usr/bin/env bash
# Scrubs a recording from record.sh so it can be committed to this public repo.
#
#   scrub.sh <raw-dir> <out-dir>
#
# The account that recorded becomes alice (id 1001), every email becomes a
# noreply address, and token fields are blanked. Then it fails if the recording
# account's login, id or node id, or any token prefix, is still there.
# Check the output by eye too: the scratch repo must hold nothing private, so
# only the account is scrubbed here.
set -euo pipefail

RAW=$1
OUT=$2
LOGIN=$(gh api user --jq .login)
ID=$(gh api user --jq .id)
NODE=$(gh api user --jq .node_id)
FAKE_NODE=$(printf '04:User1001' | base64)

mkdir -p "$OUT"
(cd "$RAW" && find . -type f) | while read -r f; do
	mkdir -p "$(dirname "$OUT/$f")"
	NODE=$NODE FAKE_NODE=$FAKE_NODE ID=$ID LOGIN=$LOGIN perl -pe '
		s/\Q$ENV{NODE}\E/$ENV{FAKE_NODE}/g;
		s/\b$ENV{ID}\b/1001/g;
		s/\Q$ENV{LOGIN}\E/alice/g;
		s/(avatars\.githubusercontent\.com\/u\/1001)\?u=[0-9a-f]+&/$1?/g;
	' "$RAW/$f" >"$OUT/$f.tmp"
	case $f in
	*.json)
		# Any email that isn't GitHub's own becomes alice's; tokens are blanked.
		jq '(.. | objects | select(has("email")) | .email | select(type == "string" and (endswith("@github.com") | not))) |= "1001+alice@users.noreply.github.com"
		  | (.. | objects | select(has("temp_clone_token")) | .temp_clone_token | select(. != null)) |= ""' \
			"$OUT/$f.tmp" >"$OUT/$f"
		rm "$OUT/$f.tmp"
		;;
	*) mv "$OUT/$f.tmp" "$OUT/$f" ;;
	esac
done

if grep -rnwE "$LOGIN|$ID|$NODE" "$OUT" || grep -rnE "gh[pousr]_[A-Za-z0-9]{10}|\?u=[0-9a-f]{20}" "$OUT"; then
	echo "scrub.sh: the account or a token is still in $OUT" >&2
	exit 1
fi
