#include "content_decryption_module.h"

#include <cstdlib>

namespace {
#if TEST_INTERFACE == 10
using Module = cdm::ContentDecryptionModule_10;
#else
using Module = cdm::ContentDecryptionModule_11;
#endif

class ChallengeCDM final : public Module {
    Host* host;
    unsigned requests = 0;
    uint32_t previousPromise = 0;
    bool requestReturned = false;
    bool renewalDelivered = false;
public:
    explicit ChallengeCDM(Host* host) : host(host) {}

    void Initialize(bool, bool, bool) override { host->OnInitialized(true); }
    void CreateSessionAndGenerateRequest(uint32_t promise, cdm::SessionType, cdm::InitDataType, const uint8_t*, uint32_t) override {
        switch (++requests) {
        case 1:
            host->OnResolveNewSessionPromise(promise, "A", 1);
            host->SendPlatformChallenge("service", 7, "challenge", 9);
            requestReturned = true;
            break;
        case 2:
            host->OnResolveNewSessionPromise(promise, "B", 1);
            host->OnSessionMessage("B", 1, cdm::kLicenseRequest, "B request", 9);
            break;
        case 3:
            if (!renewalDelivered) return;
            host->OnResolveNewSessionPromise(previousPromise, "B", 1);
            host->OnSessionMessage("C", 1, cdm::kLicenseRenewal, "C renewal", 9);
            host->OnSessionMessage("C", 1, cdm::kLicenseRequest, "C request", 9);
            host->OnSessionMessage("B", 1, cdm::kLicenseRequest, "B request", 9);
            host->OnResolveNewSessionPromise(promise, "C", 1);
            host->OnResolveNewSessionPromise(previousPromise, "B", 1);
            break;
        }
        previousPromise = promise;
    }
    void OnPlatformChallengeResponse(const cdm::PlatformChallengeResponse& response) override {
        if (requestReturned && !response.signed_data && !response.signed_data_length &&
            !response.signed_data_signature && !response.signed_data_signature_length &&
            !response.platform_key_certificate && !response.platform_key_certificate_length) {
            if (requests == 1) {
                host->OnSessionMessage("A", 1, cdm::kLicenseRequest, "A request", 9);
            } else if (requests == 2) {
                host->OnSessionMessage("A", 1, cdm::kLicenseRenewal, "A renewal", 9);
                renewalDelivered = true;
            }
        }
    }
    void Destroy() override { delete this; }
    void GetStatusForPolicy(uint32_t, const cdm::Policy&) override { std::abort(); }
    void SetServerCertificate(uint32_t, const uint8_t*, uint32_t) override { std::abort(); }
    void LoadSession(uint32_t, cdm::SessionType, const char*, uint32_t) override { std::abort(); }
    void UpdateSession(uint32_t promise, const char*, uint32_t, const uint8_t*, uint32_t) override {
        cdm::KeyInformation key{};
        key.status = cdm::kUsable;
        host->OnSessionKeysChange("A", 1, true, &key, 1);
        host->OnResolvePromise(promise);
        host->SendPlatformChallenge("service", 7, "challenge", 9);
    }
    void CloseSession(uint32_t, const char*, uint32_t) override { std::abort(); }
    void RemoveSession(uint32_t, const char*, uint32_t) override { std::abort(); }
    void TimerExpired(void*) override { std::abort(); }
    cdm::Status Decrypt(const cdm::InputBuffer_2&, cdm::DecryptedBlock*) override { std::abort(); }
    cdm::Status InitializeAudioDecoder(const cdm::AudioDecoderConfig_2&) override { std::abort(); }
    cdm::Status InitializeVideoDecoder(const cdm::VideoDecoderConfig_2&) override { std::abort(); }
    void DeinitializeDecoder(cdm::StreamType) override { std::abort(); }
    void ResetDecoder(cdm::StreamType) override { std::abort(); }
    cdm::Status DecryptAndDecodeFrame(const cdm::InputBuffer_2&, cdm::VideoFrame*) override { std::abort(); }
    cdm::Status DecryptAndDecodeSamples(const cdm::InputBuffer_2&, cdm::AudioFrames*) override { std::abort(); }
    void OnQueryOutputProtectionStatus(cdm::QueryResult, uint32_t, uint32_t) override { std::abort(); }
    void OnStorageId(uint32_t, const uint8_t*, uint32_t) override { std::abort(); }
};
}

extern "C" void* CreateCdmInstance(int version, const char*, uint32_t, GetCdmHostFunc getHost, void* data) {
    if (version != Module::kVersion) return nullptr;
    return new ChallengeCDM(static_cast<Module::Host*>(getHost(version, data)));
}
