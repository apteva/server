import{Fn}from"./main-9ncnswyy.js";import{jr}from"./entry-main-w73453h2.js";import{useEffect as f,useState as s}from"react";var e=null,l=null;function Ut(){let[r,t]=s(e||{supported:!1,levels:[],default:Fn});return f(()=>{if(e?.supported)return;let o=!0;return l||=jr.info().finally(()=>{l=null}),l.then((n)=>{if(e=n,o)t(n)}).catch(()=>{return}),()=>{o=!1}},[]),r}
export{Ut};

//# debugId=4822DB234F04D59564756E2164756E21
//# sourceMappingURL=main-cg129hfm.js.map
