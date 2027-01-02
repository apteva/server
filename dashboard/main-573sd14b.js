function ft(t){return t?.trim().toLowerCase()!=="apteva-system"}function ka(t){if(!t)return;try{let n=new URL(t,"http://localhost");if(!["127.0.0.1","localhost","[::1]"].includes(n.hostname))return;let e=Number(n.pathname.match(/^\/mcp\/(\d+)\/?$/)?.[1]);return Number.isSafeInteger(e)&&e>0?e:void 0}catch{return}}
export{ft,ka};

//# debugId=97C5C34A569A245764756E2164756E21
//# sourceMappingURL=main-573sd14b.js.map
