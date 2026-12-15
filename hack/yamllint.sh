#!/bin/sh
# yamllint config file is .yamllint.yaml in the repo
# shellcheck disable=SC2292

set -eux

IS_CONTAINER="${IS_CONTAINER:-false}"
CONTAINER_RUNTIME="${CONTAINER_RUNTIME:-podman}"

if [ "${IS_CONTAINER}" != "false" ]; then
    yamllint -c .yamllint.yaml .

    SNIPPET_DIR="$(mktemp -d)"
    trap 'rm -rf "${SNIPPET_DIR}"' EXIT

    find . -name "*.md" -not -path "./.git/*" | while IFS= read -r md_file; do
        # shellcheck disable=SC2001
        safe_name=$(echo "${md_file}" | sed 's#[/.]#_#g')
        awk -v base="${safe_name}" -v dir="${SNIPPET_DIR}" '
            # Width in columns of the leading whitespace of s, with tab stops
            # every 4 columns as in CommonMark.
            function lead_cols(s,   col, i, c) {
                col = 0
                for (i = 1; (c = substr(s, i, 1)) == " " || c == "\t"; i++)
                    col += c == "\t" ? 4 - col % 4 : 1
                return col
            }
            # Remove up to n columns of leading whitespace from s. A tab that
            # crosses column n leaves its unconsumed columns as spaces.
            function strip_cols(s, n,   col, c, width, pad) {
                col = 0
                while (col < n && ((c = substr(s, 1, 1)) == " " || c == "\t")) {
                    width = c == "\t" ? 4 - col % 4 : 1
                    s = substr(s, 2)
                    if (col + width > n) {
                        for (pad = col + width - n; pad > 0; pad--) s = " " s
                        break
                    }
                    col += width
                }
                return s
            }
            BEGIN {
                count = 0
                snippet_file = ""
            }
            # Fences may be indented (e.g. under list items). The language may
            # follow spaces and be in any case.
            !in_block && /^[ \t]*```[ \t]*[Yy][Aa]?[Mm][Ll]([ \t\r]|$)/ {
                indent = lead_cols($0)
                in_block = 1
                snippet_file = "" # current snippet file
                next
            }
            # Closing fence: backticks only (\r for CRLF checkouts), at most
            # 3 columns deeper than the opening one.
            in_block && /^[ \t]*```+[ \t\r]*$/ && lead_cols($0) <= indent + 3 {
                if (snippet_file != "")
                    close(snippet_file)
                snippet_file = ""
                in_block = 0
                next
            }
            in_block {
                # Like Markdown, strip up to the fence indent, even from lines
                # indented less.
                line = strip_cols($0, indent)
                if (snippet_file == "" && line != "") {
                    count++
                    snippet_file = sprintf("%s/%s_snippet_%03d.yaml", dir, base, count)
                }
                if (snippet_file != "")
                    print line > snippet_file
            }
        ' "${md_file}"
    done

    if [ -n "$(ls -A "${SNIPPET_DIR}" 2>/dev/null)" ]; then
        yamllint -c .yamllint.yaml -s "${SNIPPET_DIR}"
    fi
else
    "${CONTAINER_RUNTIME}" run --rm \
        --env IS_CONTAINER=TRUE \
        --volume "${PWD}:/workdir:ro,z" \
        --entrypoint sh \
        --workdir /workdir \
        docker.io/pipelinecomponents/yamllint:0.35.13@sha256:5ab5eb7da0ed5e606b07c1723fc8b275e925189f70ac259b26b7329cb5f8f44d \
        /workdir/hack/yamllint.sh "$@"
fi
