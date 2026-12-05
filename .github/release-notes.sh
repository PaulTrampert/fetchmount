#!/bin/bash
# Release notes for the commit checked out: one line per commit on main
# since the previous release tag (all of them for the first release),
# newest first, as in PaulTrampert/github-workflows' dotnet-library-publish.yml.
# PRs are squash-merged with the PR's title as the subject, so each line
# is a PR. The change-level prefix is dropped, and #123 links to the
# issue or PR (GitHub redirects /issues/<n> to /pull/<n>).
#   .github/release-notes.sh [https://github.com/OWNER/REPO]
set -euo pipefail
url=${1:-${GITHUB_SERVER_URL:-https://github.com}/${GITHUB_REPOSITORY:-PaulTrampert/fetchmount}}

prev=$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2> /dev/null || true)
echo "## Changes"
echo
n=0
for c in $(git rev-list --first-parent "${prev:+$prev..}HEAD"); do
  line=$(git log -1 --format=%s "$c")
  # Merge commits from before squash merging: the PR's title is the first
  # line of the body.
  if [[ $line =~ ^Merge\ pull\ request\ \#([0-9]+)\  ]]; then
    title=$(git log -1 --format=%b "$c" | sed -n '/./{p;q}')
    line="${title:-$line} (#${BASH_REMATCH[1]})"
  fi
  line=$(sed -E 's/^\((MAJOR|MINOR|PATCH)\) *//' <<< "$line")
  sed -E "s~(^|[^[:alnum:]_[/])#([0-9]+)\\b~\\1[#\\2]($url/issues/\\2)~g; s/^/- /" <<< "$line"
  n=$((n + 1))
done
if [ "$n" = 0 ]; then echo "- No changes"; fi
if [ -n "$prev" ]; then
  echo
  echo "Since $prev: $url/compare/$prev...$(git rev-parse HEAD)"
fi
