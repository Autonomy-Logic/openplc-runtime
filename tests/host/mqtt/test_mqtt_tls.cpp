// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "fake_clock.h"
#include "mqtt_harness.h"

#include <openssl/bio.h>
#include <openssl/evp.h>
#include <openssl/pem.h>
#include <openssl/x509.h>

#include <cstdio>
#include <string>

/** Fake time let pass after a refusal: beyond the longest retry interval, 30 s, twice over. */
static const uint64_t PAST_EVERY_RETRY_MS = 61000;

/** Real time the service gets to act on the fake time before a case looks for a connection attempt. */
static const int SETTLE_MS = 200;

static const char *const PASSWORD = "Mq-pass-184";

/** The certificates and keys the cases use, as PEM text, generated in memory once per run. */
struct TestPki
{
    std::string plant_ca_cert;
    std::string client_cert;
    std::string client_key;
    std::string other_key;
};

/** The bytes a memory BIO holds, as a string. */
static std::string bio_text(BIO *bio)
{
    char *data = nullptr;
    long len = BIO_get_mem_data(bio, &data);
    return std::string(data, static_cast<size_t>(len));
}

/** A new EC P-256 key; the caller frees it. */
static EVP_PKEY *ec_key()
{
    return EVP_PKEY_Q_keygen(nullptr, nullptr, "EC", "P-256");
}

/** `key` as PKCS#8 PEM, the form CLIENT_KEY takes. */
static std::string key_pem(EVP_PKEY *key)
{
    BIO *bio = BIO_new(BIO_s_mem());
    PEM_write_bio_PrivateKey(bio, key, nullptr, nullptr, 0, nullptr, nullptr);
    std::string pem = bio_text(bio);
    BIO_free(bio);
    return pem;
}

/** A self-signed certificate for `key` with common name `cn`, valid from a day ago for a year, as PEM. */
static std::string self_signed_pem(EVP_PKEY *key, const char *cn)
{
    X509 *cert = X509_new();
    X509_set_version(cert, 2);
    ASN1_INTEGER_set(X509_get_serialNumber(cert), 1);
    X509_gmtime_adj(X509_getm_notBefore(cert), -86400L);
    X509_gmtime_adj(X509_getm_notAfter(cert), 365L * 86400L);
    X509_set_pubkey(cert, key);
    X509_NAME *name = X509_get_subject_name(cert);
    X509_NAME_add_entry_by_txt(name, "CN", MBSTRING_ASC, reinterpret_cast<const unsigned char *>(cn), -1, -1, 0);
    X509_set_issuer_name(cert, name);
    X509_sign(cert, key, EVP_sha256());
    BIO *bio = BIO_new(BIO_s_mem());
    PEM_write_bio_X509(bio, cert);
    std::string pem = bio_text(bio);
    BIO_free(bio);
    X509_free(cert);
    return pem;
}

/** Plant CA 2026, the plc01 client certificate with its matching key, and an EC key matching neither. */
static TestPki make_pki()
{
    TestPki pki;
    EVP_PKEY *ca = ec_key();
    EVP_PKEY *client = ec_key();
    EVP_PKEY *other = ec_key();
    pki.plant_ca_cert = self_signed_pem(ca, "Plant CA 2026");
    pki.client_cert = self_signed_pem(client, "plc01");
    pki.client_key = key_pem(client);
    pki.other_key = key_pem(other);
    EVP_PKEY_free(ca);
    EVP_PKEY_free(client);
    EVP_PKEY_free(other);
    return pki;
}

/** The test PKI, made on first use. */
static const TestPki &pki()
{
    static const TestPki made = make_pki();
    return made;
}

/** The project certificate table the cases hand to the service: "plant-ca" and "plc01-cert". */
static const openplc_project_cert *project_certs()
{
    static const openplc_project_cert table[] = {
        {"plant-ca", 8, pki().plant_ca_cert.data(), pki().plant_ca_cert.size()},
        {"plc01-cert", 10, pki().client_cert.data(), pki().client_cert.size()},
    };
    return table;
}

/** Number of entries in project_certs(). */
static const size_t PROJECT_CERTS_COUNT = 2;

/** A client with TLS at its default, plc01 / Mq-pass-184, aimed at `broker`. */
static BlockClient tls_client(const fake_mqtt::Broker &broker)
{
    BlockClient c(broker.port());
    c.tls = true;
    c.username = "plc01";
    c.password = PASSWORD;
    return c;
}

/** Scans until MQTT_CLIENT reports an error, then lets fake time pass every retry interval; true when it reported one. */
static bool refused(BlockClient &c)
{
    if (!scan_until({&c}, [&] { return c.status.error; }, SERVICE_DEADLINE_MS))
        return false;
    fake_clock::advance(PAST_EVERY_RETRY_MS);
    scan_until({&c}, [] { return false; }, SETTLE_MS);
    return true;
}

/** Fails the case unless MQTT_CLIENT reports `want`, printing the code it reports instead. */
static void check_code(const BlockClient &c, openplc_mqtt_err want, const char *what)
{
    if (c.status.error_code != want)
    {
        std::printf("  FAIL  %s: got %d\n", what, static_cast<int>(c.status.error_code));
        g_failures++;
    }
}

/** The certificate name a CERT_NAME_UNKNOWN case leaves unusable. */
enum class UnknownName
{
    CaNotListed,
    ClientCertEmptyWithKey
};

/** TC71 row 4 / AC06 b5: a CA_CERT name the certificate list lacks, or a CLIENT_KEY with CLIENT_CERT empty, reports CERT_NAME_UNKNOWN (5) and opens no connection. */
static void unknown_certificate_name_sends_nothing(UnknownName input)
{
    fake_mqtt::Broker broker;
    BlockClient c = tls_client(broker);
    if (input == UnknownName::CaNotListed)
    {
        std::printf("TC71: CA \"old-ca\", not in the certificate list, reports 5 and sends nothing\n");
        c.ca_cert = "old-ca";
    }
    else
    {
        std::printf("TC71: a valid CLIENT_KEY with CLIENT_CERT empty reports 5 and sends nothing\n");
        c.client_key = pki().client_key;
    }

    CHECK(refused(c), "MQTT_CLIENT reports an error");

    check_code(c, OPENPLC_MQTT_ERR_CERT_NAME_UNKNOWN, "the error code is CERT_NAME_UNKNOWN (5)");
    CHECK(!c.status.connected, "MQTT_CLIENT is not connected");
    CHECK(broker.attempt_times().empty(), "no connection reached the broker");
    release(c);
}

/** TC72 row 3 / AC06 b3, b5: a CLIENT_KEY that does not match the CLIENT_CERT certificate reports CLIENT_KEY_MISMATCH (6) and opens no connection. */
static void mismatching_client_key_sends_nothing()
{
    std::printf("TC72: a mismatching EC P-256 key reports 6 and sends nothing\n");
    fake_mqtt::Broker broker;
    BlockClient c = tls_client(broker);
    c.client_cert = "plc01-cert";
    c.client_key = pki().other_key;

    CHECK(refused(c), "MQTT_CLIENT reports an error");

    check_code(c, OPENPLC_MQTT_ERR_CLIENT_KEY_MISMATCH, "the error code is CLIENT_KEY_MISMATCH (6)");
    CHECK(!c.status.connected, "MQTT_CLIENT is not connected");
    CHECK(broker.attempt_times().empty(), "no connection reached the broker");
    release(c);
}

/** TC72 row 4 / AC06 b3, b5: a client certificate with TLS FALSE reports CLIENT_CERT_REQUIRES_TLS (7) and opens no connection. */
static void client_certificate_without_tls_sends_nothing()
{
    std::printf("TC72: a client certificate with TLS FALSE reports 7 and sends nothing\n");
    fake_mqtt::Broker broker;
    BlockClient c = tls_client(broker);
    c.tls = false;
    c.client_cert = "plc01-cert";
    c.client_key = pki().client_key;

    CHECK(refused(c), "MQTT_CLIENT reports an error");

    check_code(c, OPENPLC_MQTT_ERR_CLIENT_CERT_REQUIRES_TLS, "the error code is CLIENT_CERT_REQUIRES_TLS (7)");
    CHECK(!c.status.connected, "MQTT_CLIENT is not connected");
    CHECK(broker.attempt_times().empty(), "no connection reached the plain broker");
    release(c);
}

int main()
{
    fake_clock::install();
    return run_cases(
        []
        {
            mqtt_service_set_project_certs(project_certs(), PROJECT_CERTS_COUNT);
            unknown_certificate_name_sends_nothing(UnknownName::CaNotListed);
            unknown_certificate_name_sends_nothing(UnknownName::ClientCertEmptyWithKey);
            mismatching_client_key_sends_nothing();
            client_certificate_without_tls_sends_nothing();
            mqtt_service_set_project_certs(nullptr, 0);
        });
}
