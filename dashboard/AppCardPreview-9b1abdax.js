import{e,Ge,at}from"./entry-main-cpjcvn3b.js";import{jsx as p}from"react/jsx-runtime";function l({project:s,install:o,component:r,request:i}){let{apps:m,ready:u}=at(s);if(!u)return null;let n=m.find((t)=>t.install_id===o&&t.source!=="integration"&&(t.serving||t.status==="running")),a=n?.mcp_name||n?.name;if(!n||!a||a==="channel-chat"||!n.ui_components?.some((t)=>t.name===r&&t.slots?.includes("chat.message_attachment")))return p("p",{className:"text-xs text-text-muted",children:e("Preview unavailable")});return p(Ge,{apps:[n],projectId:s,slot:"chat.message_attachment",comp:{app:a,name:r,props:{requestId:i}}})}export{l as default};

//# debugId=3C281033CEC7CB9A64756E2164756E21
//# sourceMappingURL=AppCardPreview-9b1abdax.js.map
