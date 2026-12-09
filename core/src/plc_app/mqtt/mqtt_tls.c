// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include <limits.h>

#include <openssl/bio.h>
#include <openssl/err.h>
#include <openssl/evp.h>
#include <openssl/pem.h>
#include <openssl/ssl.h>
#include <openssl/x509.h>

#include "mqtt_internal.h"
#include "netsvc/netsvc_text.h"
#include "netsvc/netsvc_tls.h"

/** PEM password callback that supplies none, so encrypted PEM never loads and never prompts. */
static int no_password(char *buf, int size, int rwflag, void *arg)
{
    (void)buf;
    (void)size;
    (void)rwflag;
    (void)arg;
    return 0;
}

/** A read-only memory BIO over `len` bytes of `text`, or NULL. */
static BIO *text_bio(const char *text, size_t len)
{
    if (text == NULL || len == 0 || len > INT_MAX)
        return NULL;
    return BIO_new_mem_buf(text, (int)len);
}

/** Certificate reader: trusts every certificate of the CA_CERT entry; CERT_INVALID when it holds
 * none. */
static openplc_mqtt_err trust_ca(const char *pem, size_t pem_len, void *arg)
{
    SSL_CTX *ctx = arg;
    BIO *bio     = text_bio(pem, pem_len);
    if (bio == NULL)
        return OPENPLC_MQTT_ERR_CERT_INVALID;
    X509_STORE *store = SSL_CTX_get_cert_store(ctx);
    size_t trusted    = 0;
    bool ok           = true;
    X509 *cert;
    while (ok && (cert = PEM_read_bio_X509(bio, NULL, no_password, NULL)) != NULL)
    {
        ok = X509_STORE_add_cert(store, cert) == 1;
        X509_free(cert);
        trusted++;
    }
    BIO_free(bio);
    return ok && trusted > 0 ? OPENPLC_MQTT_ERR_OK : OPENPLC_MQTT_ERR_CERT_INVALID;
}

/** Certificate reader: presents the CLIENT_CERT entry, its first certificate as the client's and
 * the rest as its chain. */
static openplc_mqtt_err present_client_cert(const char *pem, size_t pem_len, void *arg)
{
    SSL_CTX *ctx = arg;
    BIO *bio     = text_bio(pem, pem_len);
    if (bio == NULL)
        return OPENPLC_MQTT_ERR_CERT_INVALID;
    X509 *leaf = PEM_read_bio_X509(bio, NULL, no_password, NULL);
    bool ok    = leaf != NULL && SSL_CTX_use_certificate(ctx, leaf) == 1;
    X509_free(leaf);
    X509 *cert;
    while (ok && (cert = PEM_read_bio_X509(bio, NULL, no_password, NULL)) != NULL)
    {
        ok = SSL_CTX_add0_chain_cert(ctx, cert) == 1;
        if (!ok)
            X509_free(cert);
    }
    BIO_free(bio);
    return ok ? OPENPLC_MQTT_ERR_OK : OPENPLC_MQTT_ERR_CERT_INVALID;
}

/** Loads CLIENT_KEY from memory and checks it against the client certificate already set. */
static openplc_mqtt_err use_client_key(SSL_CTX *ctx, const char *key, size_t key_len)
{
    BIO *bio = text_bio(key, key_len);
    if (bio == NULL)
        return OPENPLC_MQTT_ERR_CLIENT_KEY_MISMATCH;
    EVP_PKEY *pkey = PEM_read_bio_PrivateKey(bio, NULL, no_password, NULL);
    BIO_free(bio);
    bool ok = pkey != NULL && SSL_CTX_use_PrivateKey(ctx, pkey) == 1 &&
              SSL_CTX_check_private_key(ctx) == 1;
    EVP_PKEY_free(pkey);
    return ok ? OPENPLC_MQTT_ERR_OK : OPENPLC_MQTT_ERR_CLIENT_KEY_MISMATCH;
}

/** Fills `ctx` with the trust and client credentials `cfg` names; returns the first problem. */
static openplc_mqtt_err set_credentials(SSL_CTX *ctx, const mqtt_config *cfg)
{
    if (SSL_CTX_set_default_verify_paths(ctx) != 1)
        return OPENPLC_MQTT_ERR_TLS_HANDSHAKE_FAILED;
    openplc_mqtt_err err = OPENPLC_MQTT_ERR_OK;
    if (cfg->ca_cert_name_len > 0)
        err = mqtt_certs_read(cfg->ca_cert_name, cfg->ca_cert_name_len, trust_ca, ctx);
    if (err != OPENPLC_MQTT_ERR_OK)
        return err;
    if (cfg->client_cert_name_len == 0)
        return cfg->client_key_len > 0 ? OPENPLC_MQTT_ERR_CLIENT_KEY_MISMATCH : OPENPLC_MQTT_ERR_OK;
    err =
        mqtt_certs_read(cfg->client_cert_name, cfg->client_cert_name_len, present_client_cert, ctx);
    if (err != OPENPLC_MQTT_ERR_OK)
        return err;
    return use_client_key(ctx, cfg->client_key, cfg->client_key_len);
}

openplc_mqtt_err mqtt_tls_prepare(mqtt_connection *c)
{
    openplc_mqtt_err err = OPENPLC_MQTT_ERR_TLS_HANDSHAKE_FAILED;
    SSL_CTX *ctx         = SSL_CTX_new(TLS_client_method());
    if (ctx != NULL)
    {
        SSL_CTX_set_verify(ctx, SSL_VERIFY_PEER, NULL);
        err = SSL_CTX_set_min_proto_version(ctx, TLS1_2_VERSION) == 1
                  ? set_credentials(ctx, &c->cfg)
                  : OPENPLC_MQTT_ERR_TLS_HANDSHAKE_FAILED;
        if (err == OPENPLC_MQTT_ERR_OK && netsvc_tls_configure(&c->conn, ctx, c->cfg.broker) != 0)
            err = OPENPLC_MQTT_ERR_TLS_HANDSHAKE_FAILED;
        SSL_CTX_free(ctx);
    }
    ERR_clear_error();
    netsvc_secure_zero(c->cfg.client_key, sizeof c->cfg.client_key);
    c->cfg.client_key_len = 0;
    return err;
}
