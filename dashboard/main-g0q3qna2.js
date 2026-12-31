function n(e){return e.toLowerCase().trim().replace(/\s+/g,"-")}function s(e){try{let r=JSON.parse(e||"{}");return typeof r.default_provider==="string"?n(r.default_provider):""}catch{return""}}function et(e,r){let t=(r||[]).filter((i)=>!n(i.name).endsWith("-realtime")),o=t.find((i)=>i.default)||t[0];if(o)return n(o.name);return s(e)}function Ie(e,r){try{let t=JSON.parse(e||"{}")?.model_override;if(!t||n(String(t.provider||""))!==n(r))return"";return String(t.model||"").trim()}catch{return""}}
export{et,Ie};

//# debugId=B0157BADA6ABE6AC64756E2164756E21
//# sourceMappingURL=main-g0q3qna2.js.map
