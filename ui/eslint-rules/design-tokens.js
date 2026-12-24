const colorUtility =
  "(?:bg|text|border(?:-[xytrbles])?|divide|outline|ring(?:-offset)?|inset-ring|shadow|inset-shadow|drop-shadow|text-shadow|fill|stroke|from|via|to|accent|caret|decoration|placeholder)";

const paletteColor =
  "(?:slate|gray|zinc|neutral|stone|mauve|olive|mist|taupe|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose)-\\d{2,3}|white|black";

const arbitraryColor =
  "\\[(?:color:|#|rgba?\\(|hsla?\\(|oklch\\(|oklab\\(|lab\\(|lch\\(|color-mix\\()";

const offTokenColor = new RegExp(
  `(?<![\\w-])${colorUtility}-(?:(?:${paletteColor})(?![\\w-])|${arbitraryColor})`,
);

const offTokenFont = /(?<![\w-])font-\[(?!\d+\])/;

const scrim = /(?<![\w-])bg-black\/\d+(?![\w-])/g;

const designTokens = {
  meta: {
    type: "problem",
    docs: {
      description:
        "Require the color and font tokens in ui/src/index.css instead of Tailwind palette or arbitrary values.",
    },
    schema: [],
    messages: {
      color:
        "'{{value}}' bypasses the design tokens. Use a token from ui/src/index.css, such as text-foreground, bg-muted or border-destructive.",
      font: "'{{value}}' bypasses the design tokens. Use font-sans or font-mono.",
    },
  },
  create(context) {
    function check(node, text) {
      const classes = text.replace(scrim, "");
      const color = offTokenColor.exec(classes);
      if (color) {
        context.report({ node, messageId: "color", data: { value: color[0] } });
      }
      const font = offTokenFont.exec(classes);
      if (font) {
        context.report({ node, messageId: "font", data: { value: font[0] } });
      }
    }
    return {
      Literal(node) {
        if (typeof node.value === "string") check(node, node.value);
      },
      TemplateElement(node) {
        check(node, node.value.raw);
      },
    };
  },
};

export default designTokens;
