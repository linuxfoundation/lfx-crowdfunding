<!--
Copyright (c) 2025 The Linux Foundation and each contributor.
SPDX-License-Identifier: MIT
-->
<template>
  <!-- This component might change based on Nuno's feedback -->
  <div
    :class="[
      `c-progress-bar c-progress-bar--${props.color} c-progress-bar--size-${props.size}`,
      { 'c-progress-bar--interactive': props.tooltips?.length },
    ]"
  >
    <template
      v-for="(value, index) in props.values"
      :key="`${value}-${index}`"
    >
      <!--
        No default slot on purpose: the class + inline style fall through onto
        lfx-tooltip's popover trigger element, so the trigger IS the bar segment
        (sized by .c-progress-bar__value + the inline width, coloured by
        segmentClass). It renders without slot content.
      -->
      <lfx-tooltip
        v-if="props.tooltips?.[index]"
        :class="segmentClass(index)"
        :style="segmentStyle(value)"
        :content="props.tooltips[index]"
        placement="top"
      />
      <div
        v-else
        :class="segmentClass(index)"
        :style="segmentStyle(value)"
      />
    </template>
    <div
      v-if="props.label"
      class="c-progress-bar__label"
    >
      {{ props.label }}
    </div>
    <div
      v-if="!props.hideEmpty && totalFilled < 100"
      class="c-progress-bar__empty"
    />
  </div>
</template>

<script setup lang="ts">
import type { ProgressBarType } from './types/progress-bar.types';
import LfxTooltip from '~/components/uikit/tooltip/tooltip.vue';

const props = withDefaults(
  defineProps<{
    values: number[];
    // Per-segment background classes (e.g. 'bg-[#009aff]'). Classes, not inline colours:
    // extensions like Dark Reader rewrite inline colour styles before hydration, which Vue
    // reports as a hydration mismatch.
    colorClasses?: string[];
    size?: 'small' | 'normal' | 'large';
    // TODO: change this once we have the correct types
    color?: ProgressBarType;
    label?: string;
    hideEmpty?: boolean;
    tooltips?: string[];
    minSegmentWidth?: number;
  }>(),
  {
    color: 'normal',
    size: 'normal',
    hideEmpty: false,
    label: undefined,
    colorClasses: undefined,
    tooltips: undefined,
    minSegmentWidth: undefined,
  },
);

const segmentStyle = (value: number) => ({
  width: `${value}%`,
  // Keep tiny-but-nonzero segments visible without distorting the larger ones.
  ...(props.minSegmentWidth && value > 0 ? { minWidth: `${props.minSegmentWidth}px` } : {}),
});

// A segment with its own colour class opts out of the bar's colour variant (see the scss).
const segmentClass = (index: number) => {
  const colorClass = props.colorClasses?.[index];
  return colorClass ? ['c-progress-bar__value', 'c-progress-bar__value--custom', colorClass] : 'c-progress-bar__value';
};

const totalFilled = computed(() => props.values.reduce((sum, v) => sum + v, 0));
</script>

<script lang="ts">
export default {
  name: 'LfxProgressBar',
};
</script>
