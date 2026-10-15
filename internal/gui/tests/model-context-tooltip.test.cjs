// #6635 accepts a tooltip for the windows below the large-context badge
// Run the production model-chip tooltip update without a browser.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { test } = require("node:test");

const assets = path.resolve(__dirname, "../assets");
const source = fs.readFileSync(path.join(assets, "app.js"), "utf8")
  .split("\n").find((line) => line.includes('if (m.context > 0) c.title ='));
assert.ok(source, "the provider model picker sets a tooltip on its chip");
const words = vm.runInNewContext(fs.readFileSync(path.join(assets, "i18n.js"), "utf8") + "; I18N");

function formatter(lang) {
  const page = {
    intlLang: () => lang,
    t: (s, vars) => (words[lang]?.[s] || s).replace("{n}", vars.n),
  };
  return (context, name, chip) => {
    vm.runInNewContext(source, { ...page, m: { name, context }, c: chip });
  };
}

for (const [context, want] of [[128000, "128,000"], [200000, "200,000"], [256000, "256,000"], [300000, "300,000"], [960000, "960,000"], [1048576, "1,048,576"]]) {
  test(`a provider model exposes its ${context}-token window in its tooltip`, () => {
    const model = { title: "vendor/model" };
    formatter("en")(context, "Model", model);
    assert.equal(model.title, `vendor/model\nholds ${want} tokens`);
  });
}

for (const [lang, want] of [["en", "holds 300,000 tokens"], ["zh", "上下文 300,000 tokens"], ["zh-TW", "上下文 300,000 tokens"], ["ja", "300,000 トークンまで"], ["de", "fasst 300.000 Token"]]) {
  test(`${lang}: a model with no other tooltip exposes its context`, () => {
    const model = { title: "" };
    formatter(lang)(300000, "Model", model);
    assert.equal(model.title, want);
  });
}

test("a context already in the model name still has its exact token count", () => {
  const model = { title: "vendor/model" };
  formatter("en")(1048576, "Model (1M)", model);
  assert.equal(model.title, "vendor/model\nholds 1,048,576 tokens");
});

test("unknown context leaves the model's other tooltip alone", () => {
  for (const n of [undefined, null, 0, -1]) {
    const model = { title: "vendor/model" };
    formatter("en")(n, "Model", model);
    assert.equal(model.title, "vendor/model");
  }
});
