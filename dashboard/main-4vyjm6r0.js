var Hr={large:"",medium:"",small:""};function wt(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function Vr(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{Hr,wt,Vr};

//# debugId=5FBEF65EE0D6C7FE64756E2164756E21
//# sourceMappingURL=main-4vyjm6r0.js.map
