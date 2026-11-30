#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

file="/etc/cni/net.d/10-ovn-kubernetes.conf"
if [[ ! -f ${file} ]] ; then
    echo "ERROR: ${file} does not exist"
    exit 1
fi

# Stop before the probes' 10 s timeoutSeconds, so that a slow CNI server is reported
# here rather than as a probe timeout.
curl -sS --max-time 8 --unix-socket /var/run/ovn-kubernetes/cni/ovn-cni-server.sock -X POST http://dummy/ > /dev/null 2>/root/err.txt
if [ $? -ne 0 ]; then
    echo "ERROR: ovn-cni-server.sock is not working"
    echo "$(< /root/err.txt)"
    exit 1
fi

exit 0
