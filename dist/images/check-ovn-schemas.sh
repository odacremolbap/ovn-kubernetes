#!/bin/sh
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0
#
# Usage: OVN_SCHEMA_CHECK=MODE check-ovn-schemas.sh NBDB_MODEL SBDB_MODEL [OVN_SHARE_DIR]
#
# Checks the OVN Northbound and Southbound schemas in OVN_SHARE_DIR (default
# /usr/share/ovn) against the versions that the generated libovsdb models were
# built from. NBDB_MODEL and SBDB_MODEL are go-controller/pkg/nbdb/model.go and
# go-controller/pkg/sbdb/model.go. MODE is one of:
#   compatible (default)  fail on a schema older than the models, or with
#                         another major version. Under OVSDB's schema
#                         versioning those lack columns that the models use or
#                         change them, which libovsdb refuses; a newer minor or
#                         patch version only adds, which it accepts.
#   exact                 fail on any other version.
#   off                   skip the check.

set -eu

mode="${OVN_SCHEMA_CHECK:-compatible}"
case "${mode}" in
compatible|exact) ;;
off)
    echo "check-ovn-schemas: skipped (OVN_SCHEMA_CHECK=off)"
    exit 0
    ;;
*)
    echo "check-ovn-schemas: OVN_SCHEMA_CHECK must be compatible, exact or off, got '${mode}'" >&2
    exit 2
    ;;
esac

# modelgen embeds the schema it was generated from in model.go, indented by
# two spaces per level. Only the schema's top-level "version" key sits at one
# level with a string value; a table or column of that name would be deeper.
model_version() {
    sed -n 's/^  "version": "\([0-9][0-9.]*\)",$/\1/p' "$1"
}

# version_ge A B succeeds when the x.y.z version A is B or later. A missing
# part counts as 0.
version_ge() {
    a="$1." b="$2."
    for _ in 1 2 3; do
        x="${a%%.*}" y="${b%%.*}"
        [ "${x:-0}" -gt "${y:-0}" ] && return 0
        [ "${x:-0}" -lt "${y:-0}" ] && return 1
        a="${a#*.}" b="${b#*.}"
    done
    return 0
}

check() {
    db="$1" model="$2" schema="$3"
    want="$(model_version "${model}")"
    if [ -z "${want}" ]; then
        echo "check-ovn-schemas: no schema version in ${model}" >&2
        exit 1
    fi
    got="$(ovsdb-tool schema-version "${schema}")"
    if [ "${got}" = "${want}" ]; then
        echo "check-ovn-schemas: ${db} schema ${got} matches the models"
        return
    fi
    if [ "${mode}" = compatible ] && [ "${got%%.*}" = "${want%%.*}" ] && version_ge "${got}" "${want}"; then
        echo "check-ovn-schemas: ${db} schema ${got} is newer than the models' ${want}, with the same major version"
        return
    fi
    echo "check-ovn-schemas: ${schema} is ${db} schema ${got}, but the models in ${model} are ${want} (OVN_SCHEMA_CHECK=${mode})." >&2
    echo "check-ovn-schemas: install an OVN with schema ${want}, or regenerate the models from this OVN (make modelgen)." >&2
    exit 1
}

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
    echo "usage: $0 NBDB_MODEL SBDB_MODEL [OVN_SHARE_DIR]" >&2
    exit 2
fi
share="${3:-/usr/share/ovn}"
check NB "$1" "${share}/ovn-nb.ovsschema"
check SB "$2" "${share}/ovn-sb.ovsschema"
