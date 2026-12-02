<script lang="ts">
  /**
   * The Kubi mark (Workbench Desktop `KubiIcon`, kombify-Brand Kubi tile,
   * Variant D): the head with its ears cut out of a rounded square drawn in the
   * current text colour. Inline, so it needs no asset or mask style.
   */
  let { class: className = "" }: { class?: string } = $props();
  const uid = $props.id();
  const mask = `kubi-mark-${uid}`;
</script>

<svg viewBox="0 0 24 24" aria-hidden="true" class={className}>
  <defs>
    <mask
      id={mask}
      maskUnits="userSpaceOnUse"
      x="0"
      y="0"
      width="24"
      height="24"
    >
      <rect width="24" height="24" fill="#fff" />
      <g transform="translate(12 12.4) scale(.084) translate(-120 -110)">
        <path
          d="M76 45C48 42 33 71 20 112C10 143 15 163 34 165C54 169 68 152 73 123L87 60Z"
          fill="#000"
        />
        <path
          d="M164 45C192 42 207 71 220 112C230 143 225 163 206 165C186 169 172 152 167 123L153 60Z"
          fill="#000"
        />
        <path
          d="M120 32C72 31 55 57 53 102L51 130C48 172 75 188 120 189C165 188 192 172 189 130L187 102C185 57 168 31 120 32Z"
          fill="#fff"
          stroke="#fff"
          stroke-width="24"
        />
        <path
          d="M120 32C72 31 55 57 53 102L51 130C48 172 75 188 120 189C165 188 192 172 189 130L187 102C185 57 168 31 120 32Z"
          fill="#000"
        />
        <g fill="#fff">
          <ellipse cx="86" cy="110" rx="14" ry="19" />
          <ellipse cx="154" cy="110" rx="14" ry="19" />
          <path
            d="M106 134Q120 127 134 134Q139 141 127 147Q120 150 113 147Q101 141 106 134Z"
          />
        </g>
      </g>
    </mask>
  </defs>
  <rect
    x="1"
    y="1"
    width="22"
    height="22"
    rx="6"
    fill="currentColor"
    mask={`url(#${mask})`}
  />
</svg>
