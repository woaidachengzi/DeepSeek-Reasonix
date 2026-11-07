// Browser plugin not available. Use the existing Playwright and real React,
// Mermaid, stylesheet and pan/zoom implementation; only diagnostic IPC is fake.
import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { mkdtemp, mkdir } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { createServer } from "vite";
import react from "@vitejs/plugin-react";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const output = process.env.REASONIX_QA_OUTPUT || await mkdtemp(path.join(tmpdir(), "delivery-hardening-"));
await mkdir(output, { recursive: true });
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(root, ".pw-browsers");
const { chromium } = await import("playwright");
const longTitle = "Weekly price and computed indicator — timestamped turning-point analysis with provisional observations and missing values";
const definition = `xychart-beta\n title "${longTitle}"\n x-axis [${Array.from({length:28},(_,i)=>`"2026-10-${String(i+1).padStart(2,"0")}"`).join(",")}]\n y-axis "Price" 0 --> 100\n line [${Array.from({length:28},(_,i)=>20+(i*7)%65).join(",")}]`;
const entry = `
 import React, {useState} from "react";
 import {createRoot} from "react-dom/client";
 import {LocaleProvider} from "/src/lib/i18n";
 import MermaidDiagram from "/src/components/MermaidDiagram";
 import {prepareMermaidXYChart} from "/src/components/mermaidXYChart";
 import {TauriModelTimingSettings} from "/src/tauri/TauriModelTimingSettings";
 import "/src/styles.css";
 import "/src/tauri/tauriChatWorkspace.css";
 localStorage.setItem("reasonix-lang","en");
 const api = async () => [{stage:"http_attempt",round:12,request:23,http_attempt:1,elapsed_us:125000,request_bytes:12345,status:413},{stage:"first_output",round:12,request:24,http_attempt:2,elapsed_us:25000}];
 function App(){const [dark,setDark]=useState(false); return <LocaleProvider><main style={{maxWidth:1000,margin:"0 auto",padding:16}}><h1>Delivery hardening QA</h1><button onClick={()=>{document.documentElement.setAttribute("data-theme",dark?"light":"dark");setDark(!dark);}}>Toggle theme</button><div className="chat-pane" style={{height:540}}><div style={{flex:1,minHeight:0,overflow:"auto"}}><MermaidDiagram definition={${JSON.stringify(definition)}} /></div></div><TauriModelTimingSettings sessionId="fixture" api={api}/></main></LocaleProvider>}
 window.repeatDecoration = () => { const svg=document.querySelector(".mermaid-diagram svg[aria-roledescription=xychart]"); prepareMermaidXYChart(svg,document.documentElement.getAttribute("data-theme")==="dark")?.(); };
 createRoot(document.getElementById("root")).render(<App/>);
`;
const server = await createServer({ root, configFile: false, plugins: [react(), {
 name:"delivery-hardening-fixture",
 resolveId(id) { if(id==="/hardening-qa.tsx") return id; },
 load(id) { if(id==="/hardening-qa.tsx") return entry; },
 configureServer(server) { server.middlewares.use((req,res,next)=> {
  if(req.url!=="/hardening-qa") return next();
  const html='<!doctype html><html data-theme="light"><head><title>Delivery hardening QA</title><link rel="icon" href="data:,"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><script>localStorage.setItem("reasonix-lang","en")</script><div id="root"></div><script type="module" src="/hardening-qa.tsx"></script></body></html>';
  void server.transformIndexHtml(req.url,html).then(value=>{res.setHeader("Content-Type","text/html");res.end(value);});
 }); }
}], optimizeDeps:{noDiscovery:true,include:["react","react-dom/client","react/jsx-dev-runtime","react/jsx-runtime","mermaid","lucide-react"]}, server:{host:"127.0.0.1",port:0,hmr:false}, define:{__REASONIX_COMMIT__:JSON.stringify("qa"),__REASONIX_CHANNEL__:JSON.stringify("preview")} });
let browser;
try {
 await server.listen();
 const address=server.httpServer.address();
 const url=`http://127.0.0.1:${address.port}/hardening-qa`;
 browser=await chromium.launch({headless:true, ...(process.env.REASONIX_QA_CHROME ? {executablePath:process.env.REASONIX_QA_CHROME}:existsSync(chromium.executablePath())?{}:{channel:"chrome"})});
 const page=await browser.newPage({viewport:{width:1440,height:1000},locale:"en-US"});
 const errors=[];
 page.on("pageerror",error=>errors.push(error.message));
 page.on("console",message=>{if(message.type()==="error") errors.push(message.text());});
 await page.goto(url);
 assert.equal(await page.title(),"Delivery hardening QA");
 await page.getByRole("heading",{name:"Delivery hardening QA"}).waitFor();
 await page.locator('.mermaid-diagram svg[aria-roledescription="xychart"]').waitFor({timeout:60000});
 console.log("Fixture controls:",await page.getByRole("button").allTextContents());
 await page.getByRole("button",{name:"Refresh request records"}).click();
 await page.getByRole("cell",{name:"12,345 B"}).waitFor();
 assert.equal(await page.getByRole("cell",{name:"413",exact:true}).count(),1);
 const settle=()=>page.evaluate(()=>new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve))));
 const verify=async label=>{
  await page.locator('.mermaid-diagram svg[aria-roledescription=xychart][data-reasonix-xy-ready="true"]').waitFor();
  await settle();
  const facts=await page.evaluate(()=>{
   const svg=document.querySelector('.mermaid-diagram svg[aria-roledescription=xychart]');
   const preview=svg.parentElement.getBoundingClientRect();
   const card=svg.closest(".mermaid-diagram").getBoundingClientRect();
   const labels=[...svg.querySelectorAll('.bottom-axis > .label > text')].filter(el=>el.getAttribute("visibility")!=="hidden").map(el=>el.getBoundingClientRect()).sort((a,b)=>a.left-b.left);
   return {clipped:labels.some(box=>box.top<preview.top-1||box.bottom>Math.min(preview.bottom,card.bottom)+1||box.left<preview.left-1||box.right>preview.right+1),grids:svg.querySelectorAll('.mermaid-xy-grid').length,overlap:labels.some((box,i)=>i>0&&box.left<labels[i-1].right-0.5),visible:labels.length,overflow:document.documentElement.scrollWidth>innerWidth+1,title:svg.querySelector('.chart-title > text')?.textContent,compressed:svg.querySelector('.chart-title > text')?.hasAttribute("textLength"),overlay:!!document.querySelector('vite-error-overlay')};
  });
  if(!facts.grids) console.log("SVG structure:",await page.locator(".mermaid-diagram svg[aria-roledescription=xychart]").evaluate(el=>el.outerHTML.slice(0,7000)));
  assert.equal(facts.grids,1,`${label}: repeated decoration has one grid`);
  assert(!facts.clipped,`${label}: labels clipped by preview bounds`);
  assert(!facts.overlap,`${label}: visible labels overlap`);
  assert(facts.visible>0,`${label}: labels remain usable`);
  assert(!facts.compressed,`${label}: title glyphs preserve proportions`);
  assert(!facts.overflow,`${label}: no page overflow`);
  assert(!facts.overlay,`${label}: no framework overlay`);
  console.log(`PASS ${label}`,facts);
 };
 for(const width of [1440,390]) {
  await page.setViewportSize({width,height:1000});
  for(const theme of ["light","dark"]) {
   if(theme==="dark") await page.getByRole("button",{name:"Toggle theme"}).click();
   await verify(`${width}/${theme}/fit`);
   await page.evaluate(()=>{window.repeatDecoration();window.repeatDecoration();});
   await verify(`${width}/${theme}/repeated`);
   await page.getByRole("button",{name:"Zoom out",exact:true}).click({clickCount:3});
   await verify(`${width}/${theme}/zoom-out`);
   await page.getByRole("button",{name:"Reset zoom",exact:true}).click();
   await verify(`${width}/${theme}/reset`);
   await page.screenshot({path:path.join(output,`chart-timing-${width}-${theme}.png`),fullPage:true});
   if(theme==="dark") await page.getByRole("button",{name:"Toggle theme"}).click();
  }
 }
 await page.getByRole("button",{name:"Open fullscreen"}).click();
 await page.getByRole("button",{name:"Exit fullscreen"}).waitFor();
 await verify("fullscreen");
 await page.keyboard.press("Escape");
 await page.getByRole("button",{name:"Open fullscreen"}).waitFor();
 assert.deepEqual(errors,[],"no relevant page/console errors");
 console.log(`PASS browser QA: ${url}; screenshots ${output}`);
} finally { await browser?.close(); await server.close(); }
