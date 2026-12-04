// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import { formatTitleCase } from '~/utils/formatter';

interface CategoryVisual {
  // Background class for the category's bar segment and icon bubble. A class, not an inline
  // colour: extensions like Dark Reader rewrite inline colour styles before hydration, which
  // Vue reports as a hydration mismatch.
  bgClass: string;
  icon: string;
  // Tailwind text-color class for the icon; defaults to white when unset.
  iconColor?: string;
}

enum FundingCategoryId {
  SecurityAudit = 'security audit',
  Security = 'security',
  Infrastructure = 'infrastructure',
  Community = 'community',
  Events = 'events',
  Travel = 'travel',
  Development = 'development',
  Documentation = 'documentation',
  Mentorship = 'mentorship',
  GeneralFund = 'general fund',
  Marketing = 'marketing',
  Meetups = 'meetups',
  BugBounty = 'bugbounty',
  Other = 'other',
  Uncategorised = 'uncategorised',
  Uncategorized = 'uncategorized',
}

const CATEGORY_VISUALS: Record<FundingCategoryId, CategoryVisual> = {
  [FundingCategoryId.SecurityAudit]: { bgClass: 'bg-[#fe9a00]', icon: 'shield' },
  [FundingCategoryId.Security]: { bgClass: 'bg-[#fe9a00]', icon: 'shield' },
  [FundingCategoryId.Infrastructure]: { bgClass: 'bg-[#6366f1]', icon: 'server' },
  [FundingCategoryId.Community]: { bgClass: 'bg-[#009aff]', icon: 'users' },
  [FundingCategoryId.Events]: { bgClass: 'bg-[#00bc7d]', icon: 'calendar' },
  [FundingCategoryId.Travel]: { bgClass: 'bg-[#8e51ff]', icon: 'plane' },
  [FundingCategoryId.Development]: { bgClass: 'bg-[#009aff]', icon: 'code' },
  [FundingCategoryId.Documentation]: { bgClass: 'bg-[#6b7280]', icon: 'book-open' },
  [FundingCategoryId.Mentorship]: { bgClass: 'bg-[#4b5563]', icon: 'graduation-cap' },
  [FundingCategoryId.GeneralFund]: { bgClass: 'bg-[#00bc7d]', icon: 'hand-holding-dollar' },
  [FundingCategoryId.Marketing]: { bgClass: 'bg-[#ef4444]', icon: 'bullhorn' },
  [FundingCategoryId.Meetups]: { bgClass: 'bg-[#14b8a6]', icon: 'handshake' },
  [FundingCategoryId.BugBounty]: { bgClass: 'bg-[#eab308]', icon: 'bug' },
  [FundingCategoryId.Other]: { bgClass: 'bg-[#f97316]', icon: 'circle-dot' },
  [FundingCategoryId.Uncategorised]: { bgClass: 'bg-[#14b8a6]', icon: 'circle-question' },
  [FundingCategoryId.Uncategorized]: { bgClass: 'bg-[#14b8a6]', icon: 'circle-question' },
};

// "Others" and any unmapped category use this: a light-gray bubble needs a darker icon to stay legible.
const FALLBACK: CategoryVisual = {
  bgClass: 'bg-[#e2e8f0]',
  icon: 'tag',
  iconColor: 'text-neutral-500',
};

// Display-name overrides for categories whose label should differ from the raw name.
const CATEGORY_LABELS: Partial<Record<FundingCategoryId, string>> = {
  [FundingCategoryId.GeneralFund]: 'General Funds',
};

export function getCategoryVisual(name: string): CategoryVisual {
  return CATEGORY_VISUALS[name.toLowerCase() as FundingCategoryId] ?? FALLBACK;
}

export function getCategoryLabel(name: string): string {
  return CATEGORY_LABELS[name.toLowerCase() as FundingCategoryId] ?? formatTitleCase(name);
}
