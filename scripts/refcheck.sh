#!/usr/bin/env bash
# This is scripts/refcheck.sh of refcheck v0.3.0
# (github.com/dr-dobermann/refcheck) with two differences. The variable code
# does not leave out *_test.go, since the tests here refer to real documents. The
# variable living names the documents of this repository that are still edited.
#
# Checks the references to the design documents of this repository and shows
# the places that refer to a changed or removed point.
#
# Usage: refcheck.sh [<main branch>]    (default: master)
#
# The exit code is 0 without wrong references, 1 with wrong references and 2 or
# more if the references of a file or to a document could not be checked. Needs
# refcheck in PATH, bash 4.4 or newer and git with PCRE.

# What a repository adapts.
#
# The forms of a document identifier and of a section number, as regular
# expressions that both Go and PCRE read. They describe the whole text, without
# anchors and spaces; write a digit as [0-9].
id_form='(?:SAD|ADR)-[0-9]+(?:\.[0-9]+)*'
section_form='[0-9]+[a-z]?(?:\.[0-9]+[a-z]?)*'
# The lists are pathspecs of git.
docs=docs/design
# Files in $docs that are no documents: translations.
not_docs=(":!$docs/ru")
# Files that are searched for references. Everything counts, also tests and
# data: leave a file out only for a reason, and write the reason here.
# Markdown refers to documents with a version, which is an error in code.
code=(. ":!$docs" ':!*.md')
# Documents that are still edited, such as "$docs/ADR-*.md": their references are
# checked together with the code. Leave out those that are not edited after
# their landing. The documents of the utility name invented ones in examples.
# These are the SAD, the ADRs, their translations, the two lists beside them, the
# guides, the first page of the site (docs/index.md), the READMEs of the root, of
# the examples and under internal, CONTRIBUTING.md and SECURITY.md. Left out are
# the records of one landing or of their time (docs/srd, docs/fix, docs/audit,
# docs/analytics, docs/camunda7, docs/backlog.md, CHANGELOG.md), the extract of the
# standard (docs/bpmn-spec), and docs/README.md, which shows wrong forms as examples.
living=("$docs/*.md" docs/index.md 'docs/guides/*.md' 'examples/*.md' 'internal/*.md'
	'README*.md' CONTRIBUTING.md SECURITY.md)

set -Eeuo pipefail
# The order of the output and the letters around an identifier depend on the
# locale.
export LC_ALL=C.UTF-8
trap 'echo "refcheck.sh: the command in line $LINENO failed" >&2; exit 2' ERR

# identifier is the rule of the utility for an identifier in a text, attached
# finds one with a letter right after it. The group (?>…) keeps a shorter text
# from being taken for the identifier.
identifier='(?<![\pL\p{Nd}_-])(?>'$id_form')(?![\pL\p{Nd}_-])'
attached='(?<![\pL\p{Nd}_-])(?>'$id_form')\pL[\pL\p{Nd}_]*'

root=$(git rev-parse --show-toplevel)
cd "$root"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# git_list <file> <arguments of git> writes the output of git to the file. A
# warning is a failure too: the list may be incomplete. Code 1 of "git grep"
# means that nothing is found.
git_list() {
  local list=$1 code=0
  shift
  git "$@" >>"$list" 2>"$tmp/messages" || code=$?
  [[ $1 == grep && $code == 1 ]] && code=0
  if [[ $code != 0 || -s $tmp/messages ]]; then
    cat "$tmp/messages" >&2
    echo "refcheck.sh: git $1 failed" >&2
    exit 2
  fi
}

# check_form <name> <form> refuses a form that is invalid or fits an empty text:
# with such a form nothing would be found, and the check would look clean.
echo >"$tmp/empty"
check_form() {
  : >"$tmp/fits"
  (cd "$tmp" && git_list "$tmp/fits" grep --no-index -P -e "^(?:$2)\$" -- empty) || exit 2
  if [[ -s $tmp/fits ]]; then
    echo "refcheck.sh: $1 fits an empty text: $2" >&2
    exit 2
  fi
}
check_form id_form "$id_form"
check_form section_form "$section_form"
# The utility reads the forms by the syntax of Go and may refuse one that git
# takes. Without a document it checks nothing else.
refcheck -id "$id_form" -section "$section_form" || exit 2

# index <list> <directory> prints "identifier<TAB>path" for every document of
# the list. The list of old files has the excluded ones too, since "git ls-tree"
# knows no exclusions; they are not in the directory.
index() {
  local path heading code number id
  local -a found=()
  : >"$tmp/headings"
  while IFS= read -r -d '' path; do
    [[ $path == *.md && -f $2$path ]] || continue
    code=0
    heading=$(grep -m 1 '^#' -- "$2$path") || code=$?
    # Code 1 means that there is no such line.
    if ((code > 1)); then
      echo "refcheck.sh: $path cannot be read" >&2
      exit 2
    fi
    found+=("$2$path")
    printf '%s\n' "$heading" >>"$tmp/headings"
  done <"$1"

  # The line of a heading is the number of its document.
  : >"$tmp/titles"
  (cd "$tmp" && git_list "$tmp/titles" grep --no-index -ahnoP \
    -e '^#+[ \t]+\K(?>'"$id_form"')(?=:)' -- headings) || exit 2
  while IFS=: read -r number id; do
    printf '%s\t%s\n' "$id" "${found[number - 1]}"
  done <"$tmp/titles"
}

# paths <index> <identifier> prints the paths of the documents.
paths() {
  # The empty string makes awk compare texts: 1.0 is not 1.00. A path may have
  # tabs of its own.
  id=$2 awk -F '\t' '$1 "" == ENVIRON["id"] { print substr($0, length($1) + 2) }' "$1"
}

base=$(git merge-base "${1:-master}" HEAD) || {
  echo "refcheck.sh: no common ancestor with ${1:-master}" >&2
  exit 2
}

# The documents of the common ancestor and of the working copy.
mkdir "$tmp/old" "$tmp/files"
git_list "$tmp/old.list" ls-tree -r -z --name-only "$base" -- "$docs"
if [[ -s $tmp/old.list ]]; then
  git_list "$tmp/old.tar" archive "$base" -- "$docs" "${not_docs[@]}"
  tar -xf "$tmp/old.tar" -C "$tmp/old"
fi
git_list "$tmp/new.list" ls-files -z -co --exclude-standard --deduplicate -- "$docs" "${not_docs[@]}"
index "$tmp/old.list" "$tmp/old/" >"$tmp/old.ids"
index "$tmp/new.list" "" >"$tmp/new.ids"

status=0

# search <pathspec>... finds every identifier in the files as "path NUL line NUL
# identifier". There are two searches, since --untracked leaves out a tracked file
# that .gitignore names.
: >"$tmp/found"
: >"$tmp/attached"
search() {
  # Without a pathspec git would search every file.
  (($# > 0)) || return 0
  git_list "$tmp/found" grep -znoIP -e "$identifier" -- "$@"
  git_list "$tmp/found" grep -znoIP --untracked -e "$identifier" -- "$@"
  git_list "$tmp/attached" grep -znoIP -e "$attached" -- "$@"
  git_list "$tmp/attached" grep -znoIP --untracked -e "$attached" -- "$@"
}
search "${code[@]}"
search "${living[@]}"

cut -f 1 "$tmp/old.ids" "$tmp/new.ids" | sort -u >"$tmp/ids"
# The files with references to a document are listed in a file with its number:
# an identifier may contain a slash.
declare -A number=()
while IFS= read -r id; do
  number[$id]=${#number[@]}
  : >"$tmp/files/${number[$id]}"
done <"$tmp/ids"

while IFS= read -r -d '' path && IFS= read -r -d '' line && IFS= read -r id; do
  if [[ -n ${number[$id]:-} ]]; then
    printf '%s\0' "$path" >>"$tmp/files/${number[$id]}"
  else
    printf '%s:%s: %s: no such document\n' "$path" "$line" "$id"
  fi
done <"$tmp/found" >"$tmp/unknown"

while IFS= read -r -d '' path && IFS= read -r -d '' line && IFS= read -r id; do
  printf '%s:%s: %s: a letter is attached to the identifier\n' "$path" "$line" "$id"
done <"$tmp/attached" >>"$tmp/unknown"

while IFS= read -r id; do
  old=$(paths "$tmp/old.ids" "$id")
  new=$(paths "$tmp/new.ids" "$id")
  if [[ $new == *$'\n'* ]]; then
    echo "refcheck.sh: $id: not checked, several documents have the identifier: ${new//$'\n'/, }" >&2
    ((status >= 2)) || status=2
    continue
  fi

  [[ -s $tmp/files/${number[$id]} ]] || continue
  sort -zu "$tmp/files/${number[$id]}" >"$tmp/list"
  mapfile -d '' -t files <"$tmp/list"

  versions=()
  if [[ $old == *$'\n'* && -n $new ]]; then
    echo "refcheck.sh: $id: no comparison, several old documents have the identifier" >&2
  elif [[ -n $old ]]; then
    versions+=(-old "${old%%$'\n'*}")
  fi
  [[ -n $new ]] && versions+=(-new "$new")

  # The reports of the files that could be checked are printed in any case.
  result=0
  refcheck -id "$id_form" -section "$section_form" "${versions[@]}" -- "${files[@]}" || result=$?
  ((result <= 1)) || echo "refcheck.sh: the check of $id failed" >&2
  ((result <= status)) || status=$result
done <"$tmp/ids"

if [[ -s $tmp/unknown ]]; then
  sort -u "$tmp/unknown" | sort -s -t : -k 1,1 -k 2,2n
  ((status > 0)) || status=1
fi

exit "$status"
