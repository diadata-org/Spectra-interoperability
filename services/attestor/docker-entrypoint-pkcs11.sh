#!/bin/sh
# Configures the CloudHSM/SoftHSM PKCS#11 client at container startup, then
# execs the attestor binary. Runs as part of the image's ENTRYPOINT.
#
# This step happens at startup (not build time) so the same image works
# across clusters: the cluster's trust cert and HSM IPs are cluster-specific
# and must not be baked in.
#
# Expected inputs (mounted into the container, e.g. via a Kubernetes
# ConfigMap/Secret volume):
#   PKCS11_CUSTOMER_CA_CERT_PATH   Path to the cluster's customerCA.crt.
#                                  Copied into /opt/cloudhsm/etc/customerCA.crt.
#   PKCS11_CUSTOMER_CA_CERT        The cluster's customerCA.crt contents inline
#                                  (PEM text), for setups that inject config via
#                                  plain env vars rather than a mounted file.
#                                  Written to /opt/cloudhsm/etc/customerCA.crt.
#                                  Ignored if PKCS11_CUSTOMER_CA_CERT_PATH is set.
#   PKCS11_HSM_IPS                 Space-separated list of HSM ENI IPs, e.g.
#                                  "172.31.20.161 172.31.21.44". Passed to
#                                  configure-pkcs11 -a <ip> [-a <ip> ...].
#   PKCS11_DISABLE_KEY_AVAILABILITY_CHECK
#                                  Set to "true" to pass
#                                  --disable-key-availability-check to
#                                  configure-pkcs11. Required for CloudHSM
#                                  clusters with fewer than 2 HSMs, since
#                                  CloudHSM's client otherwise refuses key
#                                  operations unless the key is replicated
#                                  across >=2 HSMs. Leave unset (or any
#                                  value other than "true") for
#                                  multi-HSM/production clusters, since
#                                  disabling this check trades away
#                                  automatic cross-HSM key durability.
#
# If neither PKCS11_CUSTOMER_CA_CERT_PATH nor PKCS11_HSM_IPS is set, this
# step is skipped entirely (e.g. for the signing_backend=privatekey case,
# or if /opt/cloudhsm/etc is already pre-populated via a mounted volume).

set -eu

# The script's own positional params are the attestor's CMD args (e.g.
# "-config /app/config.yaml"); save them before anything below reassigns $@.
attestor_args="$@"

if [ -n "${PKCS11_CUSTOMER_CA_CERT_PATH:-}" ]; then
    if [ ! -f "$PKCS11_CUSTOMER_CA_CERT_PATH" ]; then
        echo "docker-entrypoint-pkcs11: PKCS11_CUSTOMER_CA_CERT_PATH is set but file not found: $PKCS11_CUSTOMER_CA_CERT_PATH" >&2
        exit 1
    fi
    cp "$PKCS11_CUSTOMER_CA_CERT_PATH" /opt/cloudhsm/etc/customerCA.crt
elif [ -n "${PKCS11_CUSTOMER_CA_CERT:-}" ]; then
    printf '%s\n' "$PKCS11_CUSTOMER_CA_CERT" > /opt/cloudhsm/etc/customerCA.crt
fi

if [ -n "${PKCS11_HSM_IPS:-}" ]; then
    args=""
    for ip in $PKCS11_HSM_IPS; do
        args="$args -a $ip"
    done
    if [ "${PKCS11_DISABLE_KEY_AVAILABILITY_CHECK:-}" = "true" ]; then
        args="$args --disable-key-availability-check"
    fi
    # shellcheck disable=SC2086
    /opt/cloudhsm/bin/configure-pkcs11 $args
fi

# shellcheck disable=SC2086
exec /app/attestor $attestor_args
