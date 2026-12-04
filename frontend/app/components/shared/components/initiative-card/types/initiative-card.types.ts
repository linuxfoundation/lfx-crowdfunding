// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

export interface InitiativeTypeConfig {
  label: string;
  icon: string;
  colorClass: string;
  // A class, not an inline style: extensions like Dark Reader rewrite inline colour styles
  // before hydration, which Vue reports as a hydration mismatch.
  gradientClass: string;
}
