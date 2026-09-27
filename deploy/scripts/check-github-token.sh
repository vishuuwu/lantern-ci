#!/usr/bin/env bash
# check-github-token.sh: show what a GitHub token can see, without printing it.
#
# Usage: deploy/scripts/check-github-token.sh OWNER/REPO [OWNER/REPO...]
#        (paste the token when asked; input is hidden, or pipe it on stdin)
#
# Reports:
# - who the token belongs to, and its type and expiry
# - whether each repository is reachable and what the token may do there
# - whether it can register self-hosted runners, which Lantern needs
set -Eeuo pipefail

(($#)) || { sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }
command -v jq >/dev/null || { echo "jq is required" >&2; exit 2; }

if [[ -t 0 ]]; then
	read -rsp "GitHub token (hidden): " TOKEN
	echo
else
	read -r TOKEN
fi
[[ -n "$TOKEN" ]] || { echo "no token given" >&2; exit 2; }
API="${GITHUB_API:-https://api.github.com}"
hdrs="$(mktemp)"
trap 'rm -f "$hdrs"' EXIT

# gh METHOD PATH: prints "<status> <body>"; response headers land in $hdrs.
gh() {
	curl -sS -X "$1" -D "$hdrs" -o - -w '\n%{http_code}' \
		-H "Authorization: Bearer $TOKEN" -H "Accept: application/vnd.github+json" \
		-H "X-GitHub-Api-Version: 2022-11-28" "$API$2"
}
hdr() { grep -i "^$1:" "$hdrs" | head -1 | cut -d: -f2- | tr -d '\r' | sed 's/^ //' || true; }

case "$TOKEN" in
github_pat_*) kind="fine-grained personal access token" ;;
ghp_*) kind="classic personal access token" ;;
ghs_* | ghu_*) kind="GitHub App token" ;;
*) kind="unknown type" ;;
esac

echo "== Token"
out="$(gh GET /user)"; code="${out##*$'\n'}"; body="${out%$'\n'*}"
if [[ "$code" != 200 ]]; then
	echo "  GitHub rejected the token (HTTP $code): $(jq -r '.message // empty' <<<"$body")"
	exit 1
fi
echo "  belongs to:  $(jq -r '.login' <<<"$body")"
echo "  type:        $kind"
exp="$(hdr github-authentication-token-expiration)"
echo "  expires:     ${exp:-never or not reported}"
scopes="$(hdr x-oauth-scopes)"
if [[ "$kind" == classic* ]]; then echo "  scopes:      ${scopes:-none}"; fi
# For a fine-grained token this is exactly its repository selection.
out="$(gh GET "/user/repos?per_page=100&sort=full_name")"; code="${out##*$'\n'}"; body="${out%$'\n'*}"
if [[ "$code" == 200 ]]; then
	n="$(jq length <<<"$body")"
	echo "  can see:     $n repositories$( ((n == 100)) && echo ' (first 100)')"
	jq -r '.[].full_name' <<<"$body" | sed 's/^/                 /'
fi

for repo in "$@"; do
	echo
	echo "== $repo"
	out="$(gh GET "/repos/$repo")"; code="${out##*$'\n'}"; body="${out%$'\n'*}"
	case "$code" in
	200)
		echo "  reachable:   yes ($(jq -r 'if .private then "private" else "public" end' <<<"$body"), owner type $(jq -r '.owner.type' <<<"$body"))"
		echo "  your role:   $(jq -r '.permissions | to_entries | map(select(.value)) | map(.key) | join(", ")' <<<"$body")"
		;;
	404)
		owner_type="$(curl -s "$API/users/${repo%%/*}" | jq -r '.type // "unknown"')"
		echo "  reachable:   NO (404: missing, or not granted to this token)"
		if [[ "$kind" == fine-grained* && "$owner_type" == User ]]; then
			echo "  why:         ${repo%%/*} is a personal account. A fine-grained token only reaches a"
			echo "               personal account's repos if that account created the token (resource owner)."
			echo "               Collaborators can't. Ask ${repo%%/*} to create it, or move the repo to an org."
		elif [[ "$kind" == fine-grained* ]]; then
			echo "  why:         check the token's resource owner is ${repo%%/*}, the repo is selected, and an"
			echo "               org owner has approved the token (Organization settings > Personal access tokens)."
		fi
		continue
		;;
	*) echo "  reachable:   HTTP $code: $(jq -r '.message // empty' <<<"$body")"; continue ;;
	esac

	out="$(gh GET "/repos/$repo/actions/runners?per_page=1")"; code="${out##*$'\n'}"; body="${out%$'\n'*}"
	if [[ "$code" == 200 ]]; then
		echo "  runners:     can list ($(jq -r '.total_count' <<<"$body") registered)"
	else
		echo "  runners:     cannot list (HTTP $code; needs Administration: read, and admin on the repo)"
		missing="$(hdr x-accepted-github-permissions)"; [[ -n "$missing" ]] && echo "               GitHub wants: $missing"
	fi
	# Creating a registration token is harmless (expires in 1h, registers nothing).
	out="$(gh POST "/repos/$repo/actions/runners/registration-token")"; code="${out##*$'\n'}"
	if [[ "$code" == 201 ]]; then
		echo "  register:    yes: Lantern can register runners here"
	else
		echo "  register:    NO (HTTP $code): needs Administration: read and write, and admin on the repo"
		missing="$(hdr x-accepted-github-permissions)"; [[ -n "$missing" ]] && echo "               GitHub wants: $missing"
	fi
	out="$(gh GET "/repos/$repo/contents/.github/workflows")"; code="${out##*$'\n'}"
	[[ "$code" == 200 ]] && echo "  workflows:   readable" || echo "  workflows:   NOT readable (HTTP $code; needs Contents: read)"
	out="$(gh GET "/repos/$repo/actions/variables?per_page=1")"; code="${out##*$'\n'}"
	[[ "$code" == 200 ]] && echo "  variables:   readable" || echo "  variables:   not readable (HTTP $code; optional, only for switching GitHub-hosted jobs)"
done
