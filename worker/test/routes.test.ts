import { describe, expect, it } from "vitest";
import {
  brokerCredentialExchangePath,
  brokerJITConfigPath,
  brokerRunnersListPath,
  brokerScaleSetRegistrationTokenPath,
} from "../src/routes";

// Keep in sync with internal/registrar/paths.go and internal/hostcredential paths.
describe("broker HTTP paths", () => {
  it("matches Go registrar constants", () => {
    expect(brokerJITConfigPath).toBe("/v1/jitconfig");
    expect(brokerRunnersListPath).toBe("/v1/runners/list");
    expect(brokerScaleSetRegistrationTokenPath).toBe(
      "/v1/scaleset/registration-token",
    );
    expect(brokerCredentialExchangePath).toBe("/v1/credentials/exchange");
  });
});