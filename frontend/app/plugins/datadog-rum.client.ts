// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Initialises Datadog Real User Monitoring (client-only).
// Skips init gracefully when credentials are not configured (e.g. local dev).
import { datadogRum } from '@datadog/browser-rum';
import { onNuxtReady, useRuntimeConfig } from 'nuxt/app';
import {
  filterTranslatedError,
  HYDRATION_WARNING_SOURCE,
  hydrationWarningMessage,
  isInjectedEvalCspReport,
  isTranslatedPage,
  isTranslationMismatch,
  TRANSLATED_HYDRATION_ACTION,
} from '~/utils/rum';

export default defineNuxtPlugin(() => {
  const {
    public: { appEnv, appUrl, datadogRumAppId, datadogRumClientToken, appVersion },
  } = useRuntimeConfig();

  const applicationId = datadogRumAppId as string;
  const clientToken = datadogRumClientToken as string;

  if (!applicationId || !clientToken) {
    // RUM credentials not configured — skip init (e.g. local dev without DD creds).
    return;
  }

  // Set once a hydration warning shows translator markup, so the generic "Hydration completed
  // but contains mismatches." error Vue logs right after is treated as translated too.
  let translationMismatchSeen = false;
  let hydrationWarnings = 0;

  datadogRum.init({
    applicationId,
    clientToken,
    site: 'datadoghq.com',
    service: 'crowdfunding',
    env: appEnv as string,
    version: (appVersion as string) || undefined,
    sessionSampleRate: 100,
    sessionReplaySampleRate: 100,
    trackResources: true,
    trackUserInteractions: true,
    trackLongTasks: true,
    defaultPrivacyLevel: 'mask-user-input',
    traceSampleRate: 100,
    // Trace requests to the BFF (/api/* calls only).
    allowedTracingUrls: [`${appUrl as string}/api`],
    beforeSend: (event) => {
      // The CSP report-uri still sends these to Datadog Logs.
      if (isInjectedEvalCspReport(event)) return false;
      // Browser translation rewrites the DOM, which shows up as hydration mismatches. Those are
      // recorded as a custom action; other errors on a translated page are tagged
      // (-@context.translated:true excludes them).
      const translated =
        event.type === 'error' &&
        (translationMismatchSeen || isTranslatedPage(document.documentElement));
      return filterTranslatedError(event, translated);
    },
  });

  // Plugins run before the app hydrates, so this sees every mismatch warning. Only
  // hydration warnings are reported; everything still reaches the console as before.
  const warn = console.warn.bind(console);
  console.warn = (...args: unknown[]) => {
    const message = hydrationWarningMessage(args);
    if (message) {
      if (isTranslationMismatch(message)) translationMismatchSeen = true;
      hydrationWarnings += 1;
      datadogRum.addError(new Error(message), { source: HYDRATION_WARNING_SOURCE });
    }
    warn(...args);
  };

  // Translated hydration mismatches become one custom action per page load, not errors.
  // Decided here, after hydration: Vue logs its mismatch error at the first mismatch and the SDK
  // can run beforeSend in any order, so the count is only final once hydration is done.
  onNuxtReady(() => {
    if (!hydrationWarnings) return;
    if (translationMismatchSeen || isTranslatedPage(document.documentElement)) {
      datadogRum.addAction(TRANSLATED_HYDRATION_ACTION, { warnings: hydrationWarnings });
    }
  });
});
