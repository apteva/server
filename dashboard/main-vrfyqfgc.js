import{qn}from"./main-agb2b6es.js";import{Wr}from"./entry-main-ez4780yy.js";import{useEffect as f,useState as s}from"react";var e=null,l=null;function zt(){let[r,t]=s(e||{supported:!1,levels:[],default:qn});return f(()=>{if(e?.supported)return;let o=!0;return l||=Wr.info().finally(()=>{l=null}),l.then((n)=>{if(e=n,o)t(n)}).catch(()=>{return}),()=>{o=!1}},[]),r}
export{zt};

//# debugId=0E4ABDA26EB57F9A64756E2164756E21
//# sourceMappingURL=main-vrfyqfgc.js.map
