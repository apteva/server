import{e,ot,bt}from"./entry-main-9mdm19s4.js";import{jsx as p}from"react/jsx-runtime";function l({project:s,install:o,component:r,request:i}){let{apps:m,ready:u}=bt(s);if(!u)return null;let n=m.find((t)=>t.install_id===o&&t.source!=="integration"&&(t.serving||t.status==="running")),a=n?.mcp_name||n?.name;if(!n||!a||a==="channel-chat"||!n.ui_components?.some((t)=>t.name===r&&t.slots?.includes("chat.message_attachment")))return p("p",{className:"text-xs text-text-muted",children:e("Preview unavailable")});return p(ot,{apps:[n],projectId:s,slot:"chat.message_attachment",comp:{app:a,name:r,props:{requestId:i}}})}export{l as default};

//# debugId=E8A43DD92E4E48F664756E2164756E21
//# sourceMappingURL=AppCardPreview-qge0zm97.js.map
