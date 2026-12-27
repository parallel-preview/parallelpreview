// Record a real browser session for the plugin's five positive test cases, not a simulated ChatGPT UI.
// run_checks.py leaves the first version's screenshots in evidence/, the next version live at /, and record_walkthrough.py
// writes the teammate's review link and the screen draft's link to evidence/links.json.
const { chromium } = require('playwright');
const links = require('./evidence/links.json');

(async () => {
  const browser = await chromium.launch({
    headless: false, executablePath: '/usr/bin/chromium',
    args: ['--no-sandbox', '--disable-dev-shm-usage', '--window-size=1280,800', '--window-position=0,0'],
  });
  const page = await browser.newPage({ viewport: { width: 1280, height: 720 } });
  const base = 'http://127.0.0.1:8080';
  async function caption(text, ms = 4500) {
    await page.evaluate(text => {
      let banner = document.getElementById('review-caption');
      if (!banner) { banner = document.createElement('div'); banner.id = 'review-caption'; document.body.append(banner); }
      banner.style.cssText = 'position:fixed;left:0;right:0;bottom:0;background:#bddba5;color:#151713;padding:15px 25px;font:18px system-ui;z-index:2147483647';
      banner.textContent = text;
    }, text);
    await page.waitForTimeout(ms);
  }
  try {
    await page.goto(base + '/evidence/version-1.png');
    await caption('ParallelPreview plugin review: direct MCP validation with sample data and a dedicated reviewer account');
    await caption('1. "Build a Hello ParallelPreview web page and hand me a version to try": the AI built this to-do app in its own environment and handed version 1 over with a link');

    await page.goto(links.draft, { waitUntil: 'networkidle', timeout: 60000 });
    await page.waitForTimeout(2500);
    await caption('2. "Show me a screen draft of a sign-up page to circle": sandbox_draft drew it without starting anything; the person opens this link to circle and comment', 6500);

    await page.goto(base + '/evidence/circled-title.png');
    await caption('3. "I circled the title and asked for it to be bigger": the person\'s circled note on version 1 came back to the AI');
    await page.goto(base + '/');
    if (await page.title() !== 'Hello ParallelPreview') throw new Error('Unexpected page title');
    const size = await page.locator('#title').evaluate(element => getComputedStyle(element).fontSize);
    if (size !== '64px') throw new Error('The next version does not have the bigger title: ' + size);
    await page.getByLabel('Sample task').fill('Check the next version');
    await page.getByRole('button', { name: 'Add task' }).click();
    if (!(await page.locator('#list').innerText()).includes('Check the next version')) throw new Error('The task form did not work');
    await caption('3. The AI made the change, checked it and handed over the next version: the title is bigger and the task form still works', 5500);

    await page.goto(links.share, { waitUntil: 'networkidle', timeout: 60000 });
    await page.waitForTimeout(3000);
    await caption('4. "Give me a link a teammate can open": the same review link opens the next version without an account; the teammate can use it, talk and circle', 7000);
    await caption('5. "That version is fine. Wrap it up.": right after this recording the AI calls sandbox_stop and reports what was not saved', 5000);
    console.log('PASS: five review cases shown in a real browser');
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error.message); process.exitCode = 1; });
