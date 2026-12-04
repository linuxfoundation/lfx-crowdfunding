// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import { AppRoute } from '~/config/routes';

export interface NavCard {
  id: string;
  label: string;
  icon: string;
  tagline: string;
  href: string;
  // A class, not an inline style: extensions like Dark Reader rewrite inline colour styles
  // before hydration, which Vue reports as a hydration mismatch.
  gradientClass: string;
}

export const navCards: NavCard[] = [
  {
    id: 'statistics',
    label: 'Statistics',
    icon: 'chart-pie-simple',
    tagline: '$5.8M funds raised by 1,842 supporters',
    href: AppRoute.Statistics,
    gradientClass: 'bg-[linear-gradient(180deg,#ffffff_0%,#ecf4ff_100%)]',
  },
  {
    id: 'for-projects',
    label: 'For projects',
    icon: 'laptop-code',
    tagline: 'Raise funds for your open source project',
    href: AppRoute.ForProjects,
    gradientClass: 'bg-[linear-gradient(180deg,#ffffff_0%,#f1f5f9_100%)]',
  },
  {
    id: 'for-companies',
    label: 'For companies',
    icon: 'buildings',
    tagline: 'Invest in the open source your business depends on',
    href: AppRoute.ForCompanies,
    gradientClass: 'bg-[linear-gradient(180deg,#ffffff_0%,#ede9fe_100%)]',
  },
];
