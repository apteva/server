var Rr={large:"",medium:"",small:""};function yt(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function Pr(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{Rr,yt,Pr};

//# debugId=A50A8E96C4FEDCF264756E2164756E21
//# sourceMappingURL=main-pmcbtxap.js.map
