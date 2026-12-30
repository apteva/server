function n(e){return e.toLowerCase().trim().replace(/\s+/g,"-")}function s(e){try{let r=JSON.parse(e||"{}");return typeof r.default_provider==="string"?n(r.default_provider):""}catch{return""}}function Qe(e,r){let t=(r||[]).filter((i)=>!n(i.name).endsWith("-realtime")),o=t.find((i)=>i.default)||t[0];if(o)return n(o.name);return s(e)}function Ae(e,r){try{let t=JSON.parse(e||"{}")?.model_override;if(!t||n(String(t.provider||""))!==n(r))return"";return String(t.model||"").trim()}catch{return""}}
export{Qe,Ae};

//# debugId=E16B8770D6D4153A64756E2164756E21
//# sourceMappingURL=main-b8g42bzd.js.map
