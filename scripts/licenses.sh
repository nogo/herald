#!/bin/sh
set -eu

# Print the license texts of everything linked into the herald binary: the Go
# standard library and each module. Their licenses ask for these texts next to
# the binary, so release.sh puts the output into every archive.
# Usage: GOOS=linux GOARCH=amd64 scripts/licenses.sh

print_file() {
	printf '\n================ %s\n\n' "$1"
	cat "$2"
}

GOROOT=$(go env GOROOT)
print_file "Go standard library: LICENSE" "$GOROOT/LICENSE"
print_file "Go standard library: PATENTS" "$GOROOT/PATENTS"

MODULES=$(go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' .)
printf '%s\n' "$MODULES" | LC_ALL=C sort -u | while read -r path version dir; do
	found=""
	for file in "$dir"/LICENSE* "$dir"/NOTICE* "$dir"/PATENTS*; do
		[ -f "$file" ] || continue
		print_file "$path $version: $(basename "$file")" "$file"
		found=yes
	done
	[ -n "$found" ] || {
		echo "ERROR: no license file in $path $version" >&2
		exit 1
	}
done
