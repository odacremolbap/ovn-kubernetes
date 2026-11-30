# OVN patches

`Dockerfile.ubuntu.nv` applies every `*.patch` file in this directory, in
name order, with `git apply` on top of `OVN_GITREF` when it builds OVN with
`OVN_SOURCE=source`. The package sources (`uca`, `artifactory`) ignore them.

Each patch applies to the OVN tree, not to its `ovs` submodule. The patch
count is part of the OVN version, so `ovn-northd --version` prints
`<version>-g<commit>-p<count>` for a patched build and `<version>-g<commit>`
otherwise.

Name a patch after the upstream commit it backports, or say in its message
why it is not upstream, and drop it when `OVN_GITREF` moves past the fix.
