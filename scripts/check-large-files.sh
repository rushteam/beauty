#!/usr/bin/env bash
# 检查大文件与编译产物，防止二进制被误提交(一旦进入 git 历史，只能改写历史才能清除)。
#
# 用法:
#   scripts/check-large-files.sh                    # 检查 HEAD 的文件树
#   scripts/check-large-files.sh origin/main..HEAD  # 检查范围内每个提交引入的文件(包括后来又删掉的)
#
# 拦截规则:
#   - 单文件超过 LARGE_FILE_LIMIT 字节(默认 1MiB)
#   - ELF / Mach-O / PE / Java class / ar 静态库等编译产物，不论大小
# 确需提交的文件，把路径(支持 glob)逐行写进 .github/large-files-allow.txt。
set -euo pipefail

limit=${LARGE_FILE_LIMIT:-1048576}
allow_file=.github/large-files-allow.txt

allowed() {
	[ -f "$allow_file" ] || return 1
	local pat
	while IFS= read -r pat || [ -n "$pat" ]; do
		case $pat in '' | '#'*) continue ;; esac
		# shellcheck disable=SC2053
		[[ $1 == $pat ]] && return 0
	done <"$allow_file"
	return 1
}

binary_kind() {
	local magic
	magic=$(git cat-file blob "$1" | head -c 4 | od -An -tx1 | tr -d ' \n') || true
	case $magic in
	7f454c46) echo "ELF 可执行文件" ;;
	feedface | feedfacf | cefaedfe | cffaedfe) echo "Mach-O 可执行文件" ;;
	cafebabe) echo "Mach-O universal / Java class" ;;
	4d5a*) echo "PE(Windows) 可执行文件" ;;
	213c6172) echo "ar 静态库" ;;
	esac
}

list_objects() {
	if [ $# -gt 0 ]; then
		git rev-list --objects "$@"
	else
		git -c core.quotePath=false ls-tree -r HEAD | cut -d' ' -f3- | tr '\t' ' '
	fi
}

fail=0
while read -r sha type size path; do
	[ "$type" = blob ] || continue
	reason=""
	if [ "$size" -gt "$limit" ]; then
		reason=$(awk -v s="$size" -v l="$limit" '
			function h(n) { return n >= 1048576 ? sprintf("%.1fMiB", n/1048576) : sprintf("%.1fKiB", n/1024) }
			BEGIN { printf "%s，超过上限 %s", h(s), h(l) }')
	elif [ "$size" -ge 1024 ]; then
		case $path in
		*.go | *.mod | *.sum | *.md | *.proto | *.json | *.yaml | *.yml | *.toml | *.txt | *.html | *.css | *.js | *.ts | *.tsx | *.sh | *.sql | *.tmpl | *.svg | *.lua | *.rego | *.spec | *.g4) ;;
		*) reason=$(binary_kind "$sha") ;;
		esac
	fi
	[ -n "$reason" ] || continue
	allowed "$path" && continue
	echo "::error file=$path::$path: $reason"
	fail=1
done < <(list_objects "$@" | git cat-file --batch-check='%(objectname) %(objecttype) %(objectsize) %(rest)')

if [ "$fail" -ne 0 ]; then
	printf '\n%s\n%s\n' \
		"发现大文件或编译产物，请从提交中移除(改写本次提交，而不是再提交一次删除)并加入 .gitignore。" \
		"确需提交的，把路径加入 ${allow_file}。"
	exit 1
fi
echo "ok: 没有大文件或编译产物"
