function _t(t){return t?.trim().toLowerCase()!=="apteva-system"}function Ba(t){if(!t)return;try{let n=new URL(t,"http://localhost");if(!["127.0.0.1","localhost","[::1]"].includes(n.hostname))return;let e=Number(n.pathname.match(/^\/mcp\/(\d+)\/?$/)?.[1]);return Number.isSafeInteger(e)&&e>0?e:void 0}catch{return}}
export{_t,Ba};

//# debugId=4BD2C62820737E7C64756E2164756E21
//# sourceMappingURL=main-4bh2qaf9.js.map
